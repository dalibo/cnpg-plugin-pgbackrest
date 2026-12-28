// SPDX-FileCopyrightText: 2025 Dalibo <contact@dalibo.com>
//
// SPDX-License-Identifier: Apache-2.0

package instance

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	"github.com/cloudnative-pg/cnpg-i/pkg/backup"
	pgbackrestapi "github.com/dalibo/cnpg-i-pgbackrest/api/v1"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/config"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/metadata"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/pgbackrest"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	backupSourcePrimary = "primary"
	backupSourceStandby = "standby"
)

type BackupServiceImplementation struct {
	Client       client.Client
	InstanceName string
	PGDataPath   string
	backup.UnimplementedBackupServer
}

func (b BackupServiceImplementation) GetCapabilities(
	_ context.Context, _ *backup.BackupCapabilitiesRequest,
) (*backup.BackupCapabilitiesResult, error) {
	return &backup.BackupCapabilitiesResult{
		Capabilities: []*backup.BackupCapability{
			{
				Type: &backup.BackupCapability_Rpc{
					Rpc: &backup.BackupCapability_RPC{
						Type: backup.BackupCapability_RPC_TYPE_BACKUP,
					},
				},
			},
		},
	}, nil
}

func getEnvVarBackupRepoDest(
	stanzaConf pgbackrestapi.StanzaConfiguration,
	selectedRepo string,
) (string, error) {
	sRepo, err := strconv.ParseUint(selectedRepo, 10, 64)
	if err != nil {
		return "", err
	}
	repositoryCount := len(stanzaConf.S3Repositories) + len(stanzaConf.AzureRepositories)
	if sRepo == 0 || sRepo > uint64(repositoryCount) {
		return "", fmt.Errorf("repository %d is outside the %d configured repositories", sRepo, repositoryCount)
	}
	return fmt.Sprintf("PGBACKREST_REPO=%d", sRepo), nil
}

func updateBackupInfo(
	ctx context.Context,
	c client.Client,
	stanza *pgbackrestapi.Stanza,
	countByType map[string]uint16,
	firstBackup *pgbackrestapi.BackupInfo,
	lastBackup *pgbackrestapi.BackupInfo,
) error {

	key := client.ObjectKeyFromObject(stanza)

	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if err := c.Get(ctx, key, stanza); err != nil {
			return err
		}

		if firstBackup != nil {
			stanza.Status.RecoveryWindow.FirstBackup = *firstBackup
		}
		if lastBackup != nil {
			stanza.Status.RecoveryWindow.LastBackup = *lastBackup
		}

		stanza.Status.Backups.Full = countByType["full"]
		stanza.Status.Backups.Incr = countByType["incr"]
		stanza.Status.Backups.Diff = countByType["diff"]

		return c.Status().Update(ctx, stanza)
	})
}

func (b BackupServiceImplementation) Backup(
	ctx context.Context,
	request *backup.BackupRequest,
) (*backup.BackupResult, error) {
	contextLogger := log.FromContext(ctx)
	conf, err := config.NewFromClusterJSON(request.GetClusterDefinition())
	if err != nil {
		return nil, err
	}
	stanza, err := config.GetStanzaFromCluster(
		ctx,
		conf.Cluster,
		b.Client,
		(*config.PluginConfiguration).GetStanzaRef,
	)
	if err != nil {
		return nil, err
	}
	env, err := config.GetEnvVarConfig(ctx, stanza, b.Client)
	if err != nil {
		contextLogger.Error(err, "can't get envvar")
		return nil, err
	}
	selectedRepo, ok := request.Parameters["selectedRepository"]
	if !ok {
		selectedRepo = "1" // use first stanza by default
	}
	repoDestEnv, err := getEnvVarBackupRepoDest(stanza.Spec.Configuration, selectedRepo)
	if err != nil {
		return nil, err
	}
	env = append(env, repoDestEnv)
	contextLogger.Info("using repo", "repo", repoDestEnv)
	backupType := request.Parameters["backupType"]
	role, host, err := b.backupSource(ctx, conf)
	if err != nil {
		return nil, err
	}
	repositoryEnv := env
	if host != "" {
		if err := waitForPrimaryBackupListener(ctx, host); err != nil {
			return nil, err
		}
		env = append(env, pgbackrest.StandbyPrimaryEnv(host, b.PGDataPath, "/controller/run")...)
	}
	contextLogger.Info("Starting backup", "type", backupType, "source", role, "pod", b.InstanceName)
	pgb := pgbackrest.NewPgBackrestWithContext(ctx, env)
	if role == backupSourceStandby {
		err = pgb.BackupFromStandby(backupType)
	} else {
		err = pgb.Backup(backupType)
	}
	if err != nil {
		contextLogger.Error(err, "can't backup")
		return nil, err
	}

	backupsList, err := pgb.GetBackupInfo()
	if err != nil {
		return nil, err
	}

	lastBackup := pgbackrest.LatestBackup(backupsList)
	if lastBackup == nil {
		return nil, fmt.Errorf("pgBackRest completed the backup without a catalog entry")
	}
	if role == backupSourceStandby {
		if err := pgbackrest.WaitForStandbyBackupWAL(ctx, repositoryEnv, lastBackup.Archive.Start, lastBackup.Archive.Stop); err != nil {
			return nil, err
		}
	}
	firstBackup := pgbackrest.FirstBackup(backupsList)
	backupCount := pgbackrest.CountByType(backupsList)
	err = updateBackupInfo(ctx, b.Client, stanza, backupCount, firstBackup, lastBackup)
	if err != nil {
		contextLogger.Error(err, "can't update backup info")
		return nil, err
	}

	contextLogger.Info("Backup done!")
	return &backup.BackupResult{
		BackupName: lastBackup.Label,
		BeginLsn:   lastBackup.Lsn.Start,
		BeginWal:   lastBackup.Archive.Start,
		EndLsn:     lastBackup.Lsn.Stop,
		EndWal:     lastBackup.Archive.Stop,
		Online:     true,
		StartedAt:  lastBackup.Timestamp.Start,
		StoppedAt:  lastBackup.Timestamp.Stop,
		Metadata: map[string]string{
			"version":      metadata.Data.Version,
			"name":         metadata.Data.Name,
			"displayName":  metadata.Data.DisplayName,
			"backupSource": role,
			"backupPod":    b.InstanceName,
		},
	}, nil
}

func (b BackupServiceImplementation) backupSource(ctx context.Context, conf *config.PluginConfiguration) (string, string, error) {
	if !conf.BackupStandby {
		if primary := conf.Cluster.Status.CurrentPrimary; primary != "" && b.InstanceName != primary {
			return "", "", fmt.Errorf("backup on a standby requires backupStandby=true")
		}
		return backupSourcePrimary, "", nil
	}
	var cluster cnpgv1.Cluster
	if err := b.Client.Get(ctx, client.ObjectKeyFromObject(conf.Cluster), &cluster); err != nil {
		return "", "", fmt.Errorf("resolve current backup source: %w", err)
	}
	if cluster.UID != conf.Cluster.UID || cluster.Status.CurrentPrimary == "" ||
		cluster.Status.CurrentPrimary != cluster.Status.TargetPrimary {
		return "", "", fmt.Errorf("wait for CloudNativePG to settle the primary before backing up")
	}
	if b.InstanceName == cluster.Status.CurrentPrimary {
		return backupSourcePrimary, "", nil
	}
	if b.InstanceName == "" || b.PGDataPath == "" {
		return "", "", fmt.Errorf("standby backup cannot determine local instance or PGDATA")
	}
	return backupSourceStandby, pgbackrest.StandbyServiceName(cluster.Name), nil
}

func waitForPrimaryBackupListener(ctx context.Context, host string) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	dialer := net.Dialer{Timeout: 2 * time.Second}
	address := net.JoinHostPort(host, strconv.Itoa(pgbackrest.StandbyPort))
	retryTicker := time.NewTicker(time.Second)
	defer retryTicker.Stop()
	for {
		connection, err := dialer.DialContext(ctx, "tcp", address)
		if err == nil {
			return connection.Close()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("connect to the primary pgBackRest TLS listener at %s: %w", address, err)
		case <-retryTicker.C:
		}
	}
}
