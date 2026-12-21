// SPDX-FileCopyrightText: 2025 Dalibo <contact@dalibo.com>
//
// SPDX-License-Identifier: Apache-2.0

package pgbackrest

import (
	"context"
	"fmt"
	"time"

	pgbackrestapi "github.com/dalibo/cnpg-i-pgbackrest/api/v1"
	"github.com/dalibo/cnpg-i-pgbackrest/test/e2e/internal/kubernetes"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
)

func Install(
	ctx context.Context,
	k8sClient kubernetes.K8sClient,
	installSpec kubernetes.InstallSpec,
) error {
	if err := kubernetes.Apply(installSpec); err != nil {
		return err
	}
	_, err := k8sClient.DeploymentIsReady(ctx, "cnpg-system", "pgbackrest-controller", 15, 2)
	return err
}

func NewStanzaConfig(
	k8sClient kubernetes.K8sClient,
	name string,
	ns string,
	s3Repo []pgbackrestapi.S3Repository,
	azRepo []pgbackrestapi.AzureRepository,
	async bool,
) *pgbackrestapi.Stanza {
	stanza := &pgbackrestapi.Stanza{
		TypeMeta: metav1.TypeMeta{
			Kind:       "stanza",
			APIVersion: "pgbackrest.dalibo.com/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
		},
		Spec: pgbackrestapi.StanzaSpec{
			Configuration: pgbackrestapi.StanzaConfiguration{
				Name:              "my_stanza",
				S3Repositories:    s3Repo,
				AzureRepositories: azRepo,
				Archive: pgbackrestapi.ArchiveOption{
					Async: async,
				},
				Compress: &pgbackrestapi.CompressConfig{
					Type:  ptr.To("lz4"),
					Level: 7,
				},
				Delta: false,
				CustomEnvVar: map[string]string{
					"PGBACKREST_ARCHIVE_TIMEOUT": "30",
				},
			},
		},
	}
	if async {
		stanza.Spec.Configuration.ProcessMax = 2
	}
	return stanza
}

func CreateStanzaConfig(
	ctx context.Context,
	k8sClient kubernetes.K8sClient,
	name string,
	ns string,
	s3Repo []pgbackrestapi.S3Repository,
	azRepo []pgbackrestapi.AzureRepository,
	async bool,
) (*pgbackrestapi.Stanza, error) {
	stanza := NewStanzaConfig(k8sClient, name, ns, s3Repo, azRepo, async)
	if err := k8sClient.Create(ctx, stanza); err != nil {
		return nil, err
	}
	return stanza, nil
}

func GetStanza(
	ctx context.Context,
	k8sClient *kubernetes.K8sClient,
	name string,
	ns string,
) (*pgbackrestapi.Stanza, error) {
	var stanza pgbackrestapi.Stanza
	fqdn := types.NamespacedName{
		Name:      name,
		Namespace: ns,
	}
	if err := k8sClient.Get(ctx, fqdn, &stanza); err != nil {
		return nil, err
	}
	return &stanza, nil
}

func NewPluginConfig(ns, name, cpu_limit, memory_limit string) *pgbackrestapi.PluginConfig {
	return &pgbackrestapi.PluginConfig{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PluginConfig",
			APIVersion: "pgbackrest.dalibo.com/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
		},
		Spec: pgbackrestapi.PluginConfigSpec{
			Resources: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse(cpu_limit),
					corev1.ResourceMemory: resource.MustParse(memory_limit),
				},
			},
			StorageConfig: &pgbackrestapi.StorageConfig{
				StorageClass: "standard",
			},
			ExporterConfig: &pgbackrestapi.ExporterConfig{
				Enabled:         true,
				CollectInterval: 60,
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse(cpu_limit),
						corev1.ResourceMemory: resource.MustParse(memory_limit),
					},
				},
			},
		},
	}
}

func CreatePluginConfig(
	ctx context.Context,
	k8sClient kubernetes.K8sClient,
	ns, name, cpu_limit, memory_limit string,
) (*pgbackrestapi.PluginConfig, error) {
	pc := NewPluginConfig(ns, name, cpu_limit, memory_limit)
	if err := k8sClient.Create(ctx, pc); err != nil {
		return nil, err
	}
	return pc, nil
}

// WaitForStanzaCreated waits until the stanza is created for its current
// generation.
func WaitForStanzaCreated(
	ctx context.Context,
	k8sClient *kubernetes.K8sClient,
	name string,
	ns string,
	timeout time.Duration,
) (*pgbackrestapi.Stanza, error) {
	var stanza *pgbackrestapi.Stanza
	err := wait.PollUntilContextTimeout(ctx, time.Second, timeout, true,
		func(ctx context.Context) (bool, error) {
			s, err := GetStanza(ctx, k8sClient, name, ns)
			if err != nil {
				return false, err
			}
			stanza = s
			return s.IsStanzaCreated(), nil
		},
	)
	if err != nil {
		return stanza, fmt.Errorf("stanza %s/%s not marked as created: %w", ns, name, err)
	}
	return stanza, nil
}
