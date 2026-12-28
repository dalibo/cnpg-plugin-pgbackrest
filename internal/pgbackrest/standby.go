// SPDX-FileCopyrightText: 2026 Fynd
// SPDX-License-Identifier: Apache-2.0

package pgbackrest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cloudnative-pg/cloudnative-pg/pkg/postgres"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// StandbyPort is the TLS port served by the Dalibo pgBackRest sidecar.
const StandbyPort = 8433

// StandbyConfigPath is on CloudNativePG's writable controller volume.
const StandbyConfigPath = "/controller/tmp/dalibo-pgbackrest-standby.conf"

var backupWALName = regexp.MustCompile(`^[0-9A-F]{24}$`)

// WaitForStandbyBackupWAL checks the catalog's boundary WAL segments against
// the repository used for the backup. This verifies the actual archive behind
// CloudNativePG's wrapper, without using the instance's asynchronous WAL spool.
func WaitForStandbyBackupWAL(ctx context.Context, env []string, first, last string) error {
	if !backupWALName.MatchString(first) || !backupWALName.MatchString(last) {
		return fmt.Errorf("pgBackRest did not identify both WAL segments required by the standby backup")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	dir, err := os.MkdirTemp("/controller/tmp", "dalibo-standby-wal-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.FromContext(ctx).Error(err, "Could not remove temporary WAL verification files")
		}
	}()
	runner := NewPgBackrestWithContext(ctx, env)
	segments := []string{first}
	if last != first {
		segments = append(segments, last)
	}
	retryTicker := time.NewTicker(2 * time.Second)
	defer retryTicker.Stop()
	for _, segment := range segments {
		for {
			cmd := runner.run([]string{
				"archive-get", "--archive-async=n", "--lock-path=" + filepath.Join(dir, "lock"),
				segment, filepath.Join(dir, segment),
			}, nil)
			if _, err := cmd.CombinedOutput(); err != nil {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
					return fmt.Errorf("check backup WAL segment %s: %w", segment, err)
				}
			} else {
				break
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("backup WAL segment %s was not found in the repository: %w", segment, ctx.Err())
			case <-retryTicker.C:
			}
		}
	}
	return nil
}

// StandbyServiceName is the CloudNativePG-managed service selecting the primary.
func StandbyServiceName(clusterName string) string {
	return clusterName + "-dalibo-backup"
}

// StandbyPrimaryEnv adds the current primary to a backup initiated on a replica.
// PG1 remains the local replica. pgBackRest determines each host's role itself.
func StandbyPrimaryEnv(host, pgData, socketPath string) []string {
	return []string{
		"PGBACKREST_PG2_HOST=" + host,
		"PGBACKREST_PG2_HOST_TYPE=tls",
		"PGBACKREST_PG2_HOST_PORT=" + strconv.Itoa(StandbyPort),
		"PGBACKREST_PG2_HOST_CONFIG=" + StandbyConfigPath,
		"PGBACKREST_PG2_HOST_CERT_FILE=" + postgres.StreamingReplicaCertificateLocation,
		"PGBACKREST_PG2_HOST_KEY_FILE=" + postgres.StreamingReplicaKeyLocation,
		"PGBACKREST_PG2_HOST_CA_FILE=" + postgres.ServerCACertificateLocation,
		"PGBACKREST_PG2_PATH=" + pgData,
		"PGBACKREST_PG2_SOCKET_PATH=" + socketPath,
		"PGBACKREST_PG2_USER=postgres",
	}
}

// StandbyServerArgs restricts the cluster's replication certificate to one stanza.
func StandbyServerArgs(clientCN, stanza string) ([]string, error) {
	if clientCN == "" || strings.Contains(clientCN, "=") {
		return nil, fmt.Errorf("invalid pgBackRest replication certificate common name")
	}
	if stanza == "" || stanza != strings.TrimSpace(stanza) || strings.ContainsAny(stanza, "*,") {
		return nil, fmt.Errorf("standby backup requires a single pgBackRest stanza name")
	}
	return []string{
		"server",
		"--tls-server-address=0.0.0.0",
		"--tls-server-port=" + strconv.Itoa(StandbyPort),
		"--tls-server-cert-file=" + postgres.ServerCertificateLocation,
		"--tls-server-key-file=" + postgres.ServerKeyLocation,
		"--tls-server-ca-file=" + postgres.ClientCACertificateLocation,
		"--tls-server-auth=" + clientCN + "=" + stanza,
		"--config=" + StandbyConfigPath,
		"--log-level-console=off",
		"--log-level-stderr=warn",
		"--log-level-file=off",
	}, nil
}
