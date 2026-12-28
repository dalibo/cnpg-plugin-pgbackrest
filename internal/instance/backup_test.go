// SPDX-FileCopyrightText: 2026 Fynd
// SPDX-License-Identifier: Apache-2.0

package instance

import (
	"context"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	pgbackrestapi "github.com/dalibo/cnpg-i-pgbackrest/api/v1"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestBackupSelectsSecondAzureRepository(t *testing.T) {
	stanza := pgbackrestapi.StanzaConfiguration{AzureRepositories: make([]pgbackrestapi.AzureRepository, 2)}
	value, err := getEnvVarBackupRepoDest(stanza, "2")
	if err != nil || value != "PGBACKREST_REPO=2" {
		t.Fatalf("getEnvVarBackupRepoDest() = %q, %v", value, err)
	}
	if _, err := getEnvVarBackupRepoDest(stanza, "0"); err == nil {
		t.Fatal("accepted a zero-based repository number")
	}
}

func TestStandbyBackupSourceFollowsCurrentPrimary(t *testing.T) {
	const firstPod = "inventory-1"
	const secondPod = "inventory-2"

	scheme := runtime.NewScheme()
	if err := cnpgv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	request := &cnpgv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "inventory", Namespace: "bench", UID: "cluster-id"},
		Status:     cnpgv1.ClusterStatus{CurrentPrimary: firstPod, TargetPrimary: firstPod},
	}
	newPrimary := request.DeepCopy()
	newPrimary.Status.CurrentPrimary = secondPod
	newPrimary.Status.TargetPrimary = secondPod
	updating := newPrimary.DeepCopy()
	updating.Status.TargetPrimary = firstPod
	for _, tt := range []struct {
		name, pod, wantRole, wantHost string
		enabled, wantError            bool
		live                          *cnpgv1.Cluster
	}{
		{name: "replica connects through current primary service", pod: firstPod, enabled: true, live: newPrimary,
			wantRole: "standby", wantHost: "inventory-dalibo-backup"},
		{name: "prefer standby can select primary", pod: secondPod, enabled: true, live: newPrimary, wantRole: "primary"},
		{name: "reject backup during switchover", pod: firstPod, enabled: true, live: updating, wantError: true},
		{name: "reject standby when opt-in is absent", pod: secondPod, live: request, wantError: true},
		{name: "unchanged primary-only backup", pod: firstPod, live: request, wantRole: "primary"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			service := BackupServiceImplementation{
				Client:       fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.live).Build(),
				InstanceName: tt.pod,
				PGDataPath:   "/var/lib/postgresql/data/pgdata",
			}
			role, host, err := service.backupSource(context.Background(), &config.PluginConfiguration{
				Cluster: request, BackupStandby: tt.enabled,
			})
			if (err != nil) != tt.wantError || role != tt.wantRole || host != tt.wantHost {
				t.Fatalf("backupSource() = %q, %q, %v", role, host, err)
			}
		})
	}
}
