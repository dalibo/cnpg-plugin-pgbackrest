// SPDX-FileCopyrightText: 2025 Dalibo <contact@dalibo.com>
//
// SPDX-License-Identifier: Apache-2.0

package instance

import (
	"context"
	"fmt"

	"github.com/cloudnative-pg/cnpg-i/pkg/wal"
	apipgbackrest "github.com/dalibo/cnpg-i-pgbackrest/api/v1"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/config"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/pgbackrest"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type WALSrvImplementation struct {
	wal.UnimplementedWALServer
	Client     client.Client
	PGDataPath string
	PGWALPath  string
	// mutually exclusive with serverAddress
	PluginPath   string
	InstanceName string
}

// GetCapabilities gets the capabilities of the WAL service
func (WALSrvImplementation) GetCapabilities(
	context.Context,
	*wal.WALCapabilitiesRequest,
) (*wal.WALCapabilitiesResult, error) {
	return &wal.WALCapabilitiesResult{
		Capabilities: []*wal.WALCapability{
			{
				Type: &wal.WALCapability_Rpc{
					Rpc: &wal.WALCapability_RPC{
						Type: wal.WALCapability_RPC_TYPE_ARCHIVE_WAL,
					},
				},
			},
			// archive first, then we will see how to restore
			{
				Type: &wal.WALCapability_Rpc{
					Rpc: &wal.WALCapability_RPC{
						Type: wal.WALCapability_RPC_TYPE_RESTORE_WAL,
					},
				},
			},
		},
	}, nil
}

// Archive WAL through pgbackrest (currently via a S3 stanza)
func (w_impl *WALSrvImplementation) Archive(
	ctx context.Context,
	request *wal.WALArchiveRequest,
) (*wal.WALArchiveResult, error) {
	contextLogger := log.FromContext(ctx)
	walName := request.GetSourceFileName()
	stanza, err := config.GetStanza(ctx,
		request,
		w_impl.Client,
		(*config.PluginConfiguration).GetStanzaRef,
	)
	if err != nil {
		return nil, err
	}
	env, err := config.GetEnvVarConfig(ctx, stanza, w_impl.Client)
	if err != nil {
		return nil, err
	}
	pgb := pgbackrest.NewPgBackrest(env)
	if !stanza.IsStanzaCreated() {
		created, err := pgb.EnsureStanzaExists(stanza.Spec.Configuration.Name)
		if err != nil {
			return nil, fmt.Errorf("stanza creation failed: %w", err)
		}
		if created {
			contextLogger.Info("stanza created while archiving", "WAL", walName)
		}
		// not fatal: the stanza will just be checked again next time
		if err := markStanzaCreated(ctx, w_impl.Client, stanza, created); err != nil {
			contextLogger.Error(err, "can't record stanza creation in status")
		}
	}
	errCh := pgb.PushWal(context.Background(), walName)
	if err := <-errCh; err != nil {
		return nil, err
	}
	contextLogger.Info("pgBackRest archive-push successful", "WAL", walName)
	return &wal.WALArchiveResult{}, nil
}

// markStanzaCreated sets the StanzaCreated condition so next archive calls
// skip the stanza check.
func markStanzaCreated(
	ctx context.Context,
	c client.Client,
	stanza *apipgbackrest.Stanza,
	created bool,
) error {
	reason, msg := apipgbackrest.ReasonStanzaAlreadyExists, "stanza already exists on all repositories"
	if created {
		reason, msg = apipgbackrest.ReasonStanzaCreated, "stanza created on the repositories"
	}
	key := client.ObjectKeyFromObject(stanza)
	checkedGeneration := stanza.Generation
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var current apipgbackrest.Stanza
		if err := c.Get(ctx, key, &current); err != nil {
			return err
		}
		if current.Generation != checkedGeneration {
			// spec changed meanwhile: let the next call check again
			return nil
		}
		meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
			Type:               apipgbackrest.ConditionStanzaCreated,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: checkedGeneration,
			Reason:             reason,
			Message:            msg,
		})
		return c.Status().Update(ctx, &current)
	})
}

func (w WALSrvImplementation) Restore(
	ctx context.Context,
	request *wal.WALRestoreRequest,
) (*wal.WALRestoreResult, error) {
	logger := log.FromContext(ctx)
	conf, err := config.NewFromClusterJSON(request.ClusterDefinition)
	if err != nil {
		return nil, err
	}
	walName := request.GetSourceWalName()
	dstPath := request.GetDestinationFileName()

	var promotionToken string
	if conf.Cluster.Spec.ReplicaCluster != nil {
		promotionToken = conf.Cluster.Spec.ReplicaCluster.PromotionToken
	}

	var stanza *apipgbackrest.Stanza
	var getStanzaRef func(*config.PluginConfiguration) (*types.NamespacedName, error)
	switch {

	case promotionToken != "" && conf.Cluster.Status.LastPromotionToken != promotionToken:
		getStanzaRef = func(pc *config.PluginConfiguration) (*types.NamespacedName, error) {
			return pc.GetReplicaStanzaRef()
		}

	case conf.Cluster.IsReplica() && conf.Cluster.Status.CurrentPrimary == w.InstanceName:
		getStanzaRef = func(pc *config.PluginConfiguration) (*types.NamespacedName, error) {
			return pc.GetReplicaStanzaRef()
		}

	case conf.Cluster.Status.CurrentPrimary == "":
		getStanzaRef = func(pc *config.PluginConfiguration) (*types.NamespacedName, error) {
			return pc.GetRecoveryStanzaRef()
		}
	}
	if getStanzaRef == nil {
		return nil, fmt.Errorf("recovery not configured")
	}
	stanza, err = config.GetStanza(
		ctx,
		request,
		w.Client,
		getStanzaRef,
	)
	if err != nil {
		return nil, err
	}
	env, err := config.GetEnvVarConfig(ctx, stanza, w.Client)
	if err != nil {
		return nil, err
	}
	logger.Info("Restoring WAL", "WAL", walName, "destination", dstPath)

	pgb := pgbackrest.NewPgBackrest(env)
	errCh := pgb.GetWAL(ctx, walName, dstPath)
	if err := <-errCh; err != nil {
		return nil, err
	}

	logger.Info("Successfully restored WAL", "WAL", walName, "destination", dstPath)

	return &wal.WALRestoreResult{}, nil
}

func (WALSrvImplementation) SetFirstRequired(
	_ context.Context,
	_ *wal.SetFirstRequiredRequest,
) (*wal.SetFirstRequiredResult, error) {
	// TODO ask what the purpose of that method
	panic("implement me")
}

func (WALSrvImplementation) Status(
	_ context.Context,
	_ *wal.WALStatusRequest,
) (*wal.WALStatusResult, error) {
	// TODO ask what the purpose of that method
	panic("implement me")
}
