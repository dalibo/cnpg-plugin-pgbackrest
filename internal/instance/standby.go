// SPDX-FileCopyrightText: 2026 Fynd
// SPDX-License-Identifier: Apache-2.0

package instance

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	"github.com/cloudnative-pg/cloudnative-pg/pkg/postgres"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/config"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/metadata"
	"github.com/dalibo/cnpg-i-pgbackrest/internal/pgbackrest"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type standbyServer struct {
	client     client.Client
	clusterKey client.ObjectKey
}

type standbyProcess struct {
	command *exec.Cmd
	exited  chan error
	stanza  string
	certs   [sha256.Size]byte
}

// Start keeps the TLS listener available on every opted-in instance so it can
// serve backups immediately after a role change. The listener needs no repository credentials.
func (s *standbyServer) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("standby-backup")
	certificateChecks := time.NewTicker(10 * time.Second)
	defer certificateChecks.Stop()
	configChecks := time.NewTicker(2 * time.Minute)
	defer configChecks.Stop()

	var stanza string
	refresh := func() {
		request, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		name, err := s.stanza(request)
		if err != nil {
			logger.Error(err, "Cannot refresh standby backup configuration")
			return
		}
		stanza = name
	}
	refresh()

	var running *standbyProcess
	defer func() {
		if running != nil {
			running.stop()
		}
	}()
	for ctx.Err() == nil {
		if running != nil && running.stanza != stanza {
			running.stop()
			running = nil
		}
		if stanza != "" {
			cn, certs, err := standbyCertificates()
			switch {
			case err != nil:
				logger.V(1).Info("Waiting for CloudNativePG TLS certificates", "error", err.Error())
			case running == nil || running.certs != certs:
				if running != nil {
					running.stop()
				}
				running, err = startStandbyProcess(ctx, cn, stanza, certs)
				if err != nil {
					logger.Error(err, "Cannot start the pgBackRest TLS listener")
				}
			}
		}

		var exited <-chan error
		if running != nil {
			exited = running.exited
		}
		select {
		case <-ctx.Done():
			return nil
		case <-certificateChecks.C:
		case <-configChecks.C:
			refresh()
		case err := <-exited:
			logger.Info("The pgBackRest TLS listener exited", "error", err)
			_ = syscall.Kill(-running.command.Process.Pid, syscall.SIGKILL)
			running = nil
			// Pace retries when the command exits immediately.
			select {
			case <-ctx.Done():
				return nil
			case <-certificateChecks.C:
			}
		}
	}
	return nil
}

func (s *standbyServer) stanza(ctx context.Context) (string, error) {
	var cluster cnpgv1.Cluster
	if err := s.client.Get(ctx, s.clusterKey, &cluster); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if !slices.Contains(cnpgv1.GetPluginConfigurationEnabledPluginNames(cluster.Spec.Plugins), metadata.PluginName) {
		return "", nil
	}
	conf, err := config.NewFromCluster(&cluster)
	if err != nil || !conf.BackupStandby {
		return "", err
	}
	stanza, err := config.GetStanzaFromCluster(ctx, &cluster, s.client, (*config.PluginConfiguration).GetStanzaRef)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return stanza.Spec.Configuration.Name, nil
}

func standbyCertificates() (string, [sha256.Size]byte, error) {
	var fingerprint [sha256.Size]byte
	paths := []string{
		postgres.ServerCertificateLocation, postgres.ServerKeyLocation,
		postgres.ClientCACertificateLocation, postgres.StreamingReplicaCertificateLocation,
	}
	files := make([][]byte, len(paths))
	hash := sha256.New()
	for i, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fingerprint, err
		}
		files[i] = data
		_, _ = fmt.Fprintf(hash, "%d:", len(data))
		_, _ = hash.Write(data)
	}
	if _, err := tls.X509KeyPair(files[0], files[1]); err != nil {
		return "", fingerprint, err
	}
	if !x509.NewCertPool().AppendCertsFromPEM(files[2]) {
		return "", fingerprint, fmt.Errorf("invalid CloudNativePG client CA certificate")
	}
	block, _ := pem.Decode(files[3])
	if block == nil || block.Type != "CERTIFICATE" {
		return "", fingerprint, fmt.Errorf("invalid CloudNativePG replication certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", fingerprint, err
	}
	copy(fingerprint[:], hash.Sum(nil))
	return cert.Subject.CommonName, fingerprint, nil
}

func startStandbyProcess(ctx context.Context, cn, stanza string, certs [sha256.Size]byte) (*standbyProcess, error) {
	args, err := pgbackrest.StandbyServerArgs(cn, stanza)
	if err != nil {
		return nil, err
	}
	// The remote backup worker reads this file. The server command itself does
	// not accept --lock-path, and its default /tmp is read-only in the sidecar.
	const standbyConfig = "[global]\nlock-path=/controller/tmp/pgbackrest-cnpg-plugin.lock\n"
	if err := os.WriteFile(pgbackrest.StandbyConfigPath, []byte(standbyConfig), 0600); err != nil {
		return nil, fmt.Errorf("write pgBackRest standby server configuration: %w", err)
	}
	cmd := exec.CommandContext(ctx, "pgbackrest", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "PGBACKREST_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	running := &standbyProcess{command: cmd, stanza: stanza, certs: certs, exited: make(chan error, 1)}
	go func() { running.exited <- cmd.Wait() }()
	return running, nil
}

func (s *standbyProcess) stop() {
	_ = s.command.Process.Signal(syscall.SIGTERM)
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	select {
	case <-s.exited:
	case <-timeout.C:
		_ = s.command.Process.Kill()
		<-s.exited
	}
	_ = syscall.Kill(-s.command.Process.Pid, syscall.SIGKILL)
}
