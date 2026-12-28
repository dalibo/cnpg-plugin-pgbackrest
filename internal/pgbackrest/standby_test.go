// SPDX-FileCopyrightText: 2026 Fynd
// SPDX-License-Identifier: Apache-2.0

package pgbackrest

import (
	"context"
	"slices"
	"testing"
)

func TestStandbyBackupRequiresCatalogWAL(t *testing.T) {
	if err := WaitForStandbyBackupWAL(context.Background(), nil, "000000010000000000000002", ""); err == nil {
		t.Fatal("accepted a backup without its final WAL segment")
	}
}

func TestStandbyTLSAuthorizesOnlyOneStanza(t *testing.T) {
	args, err := StandbyServerArgs("streaming_replica", "inventory")
	if err != nil || !slices.Contains(args, "--tls-server-auth=streaming_replica=inventory") {
		t.Fatalf("StandbyServerArgs() = %v, %v", args, err)
	}
	if !slices.Contains(args, "--config="+StandbyConfigPath) {
		t.Fatalf("TLS listener would use the default pgBackRest configuration: %v", args)
	}
	for _, stanza := range []string{"", "*", "inventory,other"} {
		if _, err := StandbyServerArgs("streaming_replica", stanza); err == nil {
			t.Fatalf("accepted invalid stanza %q", stanza)
		}
	}
	if _, err := StandbyServerArgs("replica=other", "inventory"); err == nil {
		t.Fatal("accepted a common name containing the pgBackRest auth separator")
	}
}

func TestStandbyPrimaryUsesVerifiedTLS(t *testing.T) {
	env := StandbyPrimaryEnv("inventory-dalibo-backup", "/pgdata", "/controller/run")
	for _, want := range []string{
		"PGBACKREST_PG2_HOST=inventory-dalibo-backup", "PGBACKREST_PG2_HOST_TYPE=tls",
		"PGBACKREST_PG2_HOST_PORT=8433", "PGBACKREST_PG2_PATH=/pgdata",
		"PGBACKREST_PG2_HOST_CONFIG=" + StandbyConfigPath,
		"PGBACKREST_PG2_SOCKET_PATH=/controller/run",
	} {
		if !slices.Contains(env, want) {
			t.Errorf("standby connection is missing %q", want)
		}
	}
}
