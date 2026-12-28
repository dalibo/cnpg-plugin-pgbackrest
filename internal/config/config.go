// SPDX-FileCopyrightText: 2025 Dalibo <contact@dalibo.com>
//
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"fmt"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	"github.com/cloudnative-pg/cnpg-i-machinery/pkg/pluginhelper/decoder"
	machineryapi "github.com/cloudnative-pg/machinery/pkg/api"
	"github.com/cloudnative-pg/machinery/pkg/stringset"
	pgbackrestapi "github.com/dalibo/cnpg-i-pgbackrest/api/v1"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/metadata"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/utils"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type PluginConfiguration struct {
	Cluster           *cnpgv1.Cluster
	ServerName        string
	PluginConfigRef   string
	StanzaRef         string
	RecoveryStanzaRef string
	ReplicaStanzaRef  string
	BackupStandby     bool
}

type Plugin struct {
	Cluster *cnpgv1.Cluster
	// Parameters are the configuration parameters of this plugin
	Parameters  map[string]string
	PluginIndex int
}

func NewPlugin(cluster cnpgv1.Cluster, pluginName string) *Plugin {
	result := &Plugin{Cluster: &cluster}

	result.PluginIndex = -1
	for idx, cfg := range result.Cluster.Spec.Plugins {
		if cfg.Name == pluginName {
			result.PluginIndex = idx
			result.Parameters = cfg.Parameters
		}
	}

	return result
}

func getRecovParams(cluster *cnpgv1.Cluster) map[string]string {
	if cluster.Spec.Bootstrap == nil || cluster.Spec.Bootstrap.Recovery == nil {
		return nil
	}

	recoveryConfig := cluster.Spec.Bootstrap.Recovery
	if len(recoveryConfig.Source) == 0 {
		// Plugin-based recovery is supported only with
		// An external cluster definition
		return nil
	}

	recoveryExternalCluster, found := cluster.ExternalCluster(recoveryConfig.Source)
	if !found || recoveryExternalCluster.PluginConfiguration == nil ||
		recoveryExternalCluster.PluginConfiguration.Name != metadata.PluginName {
		// This error should have already been detected
		// by the validating webhook.
		return nil
	}

	return recoveryExternalCluster.PluginConfiguration.Parameters
}

func getReplicaParams(cluster *cnpgv1.Cluster) map[string]string {

	if cluster.Spec.ReplicaCluster == nil || len(cluster.Spec.ReplicaCluster.Source) == 0 {
		return nil
	}

	replicaSource, found := cluster.ExternalCluster(
		cluster.Spec.ReplicaCluster.Source,
	)
	if !found || replicaSource.PluginConfiguration == nil || replicaSource.PluginConfiguration.Name != metadata.PluginName {
		return nil
	}

	return replicaSource.PluginConfiguration.Parameters

}

func NewFromClusterJSON(clusterJSON []byte) (*PluginConfiguration, error) {
	var res cnpgv1.Cluster
	if err := decoder.DecodeObjectLenient(clusterJSON, &res); err != nil {
		return nil, fmt.Errorf("cluster not found")
	}
	return NewFromCluster(&res)
}

func NewFromCluster(cluster *cnpgv1.Cluster) (*PluginConfiguration, error) {
	helper := NewPlugin(
		*cluster,
		metadata.PluginName,
	)
	standby := helper.Parameters["backupStandby"]
	if standby != "" && standby != "true" && standby != "false" {
		return nil, fmt.Errorf("backupStandby must be true or false")
	}
	serverName := cluster.Name
	recovObjName := ""
	pluginConfigRef := ""
	if pcr, ok := helper.Parameters["pluginConfigRef"]; ok {
		pluginConfigRef = pcr
	}
	if recovParams := getRecovParams(cluster); recovParams != nil {
		recovObjName = recovParams["stanzaRef"]
		if pcr, ok := recovParams["pluginConfigRef"]; ok {
			pluginConfigRef = pcr
		}
	}
	repliObjName := ""
	if repliParams := getReplicaParams(cluster); repliParams != nil {
		repliObjName = repliParams["stanzaRef"]
		if pcr, ok := repliParams["pluginConfigRef"]; ok {
			pluginConfigRef = pcr
		}
	}
	result := &PluginConfiguration{
		Cluster:           cluster,
		ServerName:        serverName,
		PluginConfigRef:   pluginConfigRef,
		StanzaRef:         helper.Parameters["stanzaRef"],
		RecoveryStanzaRef: recovObjName,
		ReplicaStanzaRef:  repliObjName,
		BackupStandby:     standby == "true",
	}
	return result, nil
}

func (c *PluginConfiguration) GetReplicaStanzaRef() (*types.NamespacedName, error) {
	if len(c.ReplicaStanzaRef) > 0 {
		return &types.NamespacedName{
			Name:      c.ReplicaStanzaRef,
			Namespace: c.Cluster.Namespace,
		}, nil

	}
	return nil, fmt.Errorf("replica stanza not configured")
}

func (c *PluginConfiguration) GetStanzaRef() (*types.NamespacedName, error) {
	if len(c.StanzaRef) > 0 {
		return &types.NamespacedName{
			Name:      c.StanzaRef,
			Namespace: c.Cluster.Namespace,
		}, nil
	}
	return nil, fmt.Errorf("stanza not configured")
}

func (c *PluginConfiguration) GetRecoveryStanzaRef() (*types.NamespacedName, error) {
	if len(c.RecoveryStanzaRef) > 0 {
		return &types.NamespacedName{
			Name:      c.RecoveryStanzaRef,
			Namespace: c.Cluster.Namespace,
		}, nil
	}
	return nil, fmt.Errorf("recovery stanza not configured")
}

func (c *PluginConfiguration) GetSharedPluginConfig() (*types.NamespacedName, error) {
	if len(c.PluginConfigRef) > 0 {
		return &types.NamespacedName{
			Name:      c.PluginConfigRef,
			Namespace: c.Cluster.Namespace,
		}, nil
	}
	return nil, fmt.Errorf("no shared plugin configuration available")
}

// GetReferredPgBackrestObjectKey the list of pgbackrest objects referred by this
// plugin configuration
func (c *PluginConfiguration) GetReferredPgBackrestObjectKey() []types.NamespacedName {
	objectNames := stringset.New()
	if len(c.StanzaRef) > 0 {
		objectNames.Put(c.StanzaRef)
	}
	if len(c.RecoveryStanzaRef) > 0 {
		objectNames.Put(c.RecoveryStanzaRef)
	}
	if len(c.ReplicaStanzaRef) > 0 {
		objectNames.Put(c.ReplicaStanzaRef)
	}
	res := make([]types.NamespacedName, 0, 3)
	for _, name := range objectNames.ToSortedList() {
		res = append(
			res, types.NamespacedName{
				Name:      name,
				Namespace: c.Cluster.Namespace,
			},
		)
	}
	return res
}

// helper to decode secret values
func decodeSecretVal(
	ctx context.Context,
	c client.Client,
	ns string,
	ref *machineryapi.SecretKeySelector,
) (string, error) {
	raw, err := utils.GetValueFromSecret(ctx, c, ns, ref)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func GetEnvVarConfig(
	ctx context.Context,
	stanza *pgbackrestapi.Stanza,
	c client.Client,
) ([]string, error) {
	conf := stanza.Spec.Configuration
	ns := stanza.Namespace
	env, err := conf.ToEnv()
	if err != nil {
		return nil, err
	}
	s3env, err := getEnvVarForS3(ctx, c, ns, conf.S3Repositories, 1)
	if err != nil {
		return nil, err
	}
	env = append(env, s3env...)
	azureEnv, err := getEnvVarForAzure(
		ctx,
		c,
		ns,
		conf.AzureRepositories,
		len(conf.S3Repositories)+1,
	)
	if err != nil {
		return nil, err
	}
	env = append(env, azureEnv...)
	return env, nil
}

func getEnvVarForS3(
	ctx context.Context,
	c client.Client,
	ns string,
	repositories []pgbackrestapi.S3Repository,
	startId int,
) ([]string, error) {
	s3env := make([]string, 0, len(repositories))
	for i, r := range repositories {
		prefix := fmt.Sprintf("PGBACKREST_REPO%d_", startId+i)
		if sRef := r.SecretRef; sRef != nil {
			aKey, err := decodeSecretVal(ctx, c, ns, sRef.AccessKeyIDReference)
			if err != nil {
				return nil, fmt.Errorf("cannot decode S3 secret: %w (missing or invalid)", err)
			}
			sKey, err := decodeSecretVal(ctx, c, ns, sRef.SecretAccessKeyReference)
			if err != nil {
				return nil, fmt.Errorf("cannot decode S3 key: %w (missing or invalid)", err)
			}
			s3env = append(
				s3env,
				fmt.Sprintf("%sS3_KEY=%s", prefix, aKey),
				fmt.Sprintf("%sS3_KEY_SECRET=%s", prefix, sKey),
			)
		}
		if r.Cipher != nil {
			encKey, err := decodeSecretVal(ctx, c, ns, r.Cipher.PassReference)
			if err != nil {
				return nil, fmt.Errorf("cannot decode cipher secret: %w", err)
			}
			s3env = append(s3env, fmt.Sprintf("%sCIPHER_PASS=%s", prefix, encKey))
		}
		// build env var names
		s3env = append(s3env, fmt.Sprintf("%sTYPE=s3", prefix))
	}
	return s3env, nil
}

func getEnvVarForAzure(
	ctx context.Context,
	c client.Client,
	ns string,
	repositories []pgbackrestapi.AzureRepository,
	startId int,
) ([]string, error) {
	azureEnv := make([]string, 0, len(repositories))
	for i, r := range repositories {
		prefix := fmt.Sprintf("PGBACKREST_REPO%d_", (startId + i))
		if sRef := r.SecretRef; sRef != nil {
			sKey, err := decodeSecretVal(ctx, c, ns, sRef.KeyReference)
			if err != nil {
				return nil, fmt.Errorf("cannot decode Azure secret: %w (missing or invalid)", err)
			}

			azureEnv = append(azureEnv, fmt.Sprintf("%sAZURE_KEY=%s", prefix, sKey))
		}
		azureEnv = append(azureEnv, fmt.Sprintf("%sTYPE=azure", prefix))
	}
	return azureEnv, nil
}

type ClusterDefinitionGetter interface {
	GetClusterDefinition() []byte
}

type StanzaRefGetter func(*PluginConfiguration) (*client.ObjectKey, error)

func GetStanza(ctx context.Context,
	c ClusterDefinitionGetter,
	cl client.Client,
	getRef StanzaRefGetter,
) (*pgbackrestapi.Stanza, error) {
	cDef := c.GetClusterDefinition()
	pluginConf, err := NewFromClusterJSON(cDef)
	if err != nil {
		return nil, err
	}
	return getStanzaFromPluginConf(ctx, cl, pluginConf, getRef)
}

func getStanzaFromPluginConf(
	ctx context.Context,
	cl client.Client,
	pluginConf *PluginConfiguration,
	getRef StanzaRefGetter,
) (*pgbackrestapi.Stanza, error) {
	stanzaFQDN, err := getRef(pluginConf)
	if err != nil {
		return nil, err
	}
	var stanza pgbackrestapi.Stanza
	if err := cl.Get(ctx, *stanzaFQDN, &stanza); err != nil {
		return nil, err
	}
	return &stanza, nil

}

func GetStanzaFromCluster(
	ctx context.Context,
	cluster *cnpgv1.Cluster,
	cl client.Client,
	getRef StanzaRefGetter,
) (*pgbackrestapi.Stanza, error) {
	pluginConf, err := NewFromCluster(cluster)
	if err != nil {
		return nil, err
	}
	return getStanzaFromPluginConf(ctx, cl, pluginConf, getRef)
}
