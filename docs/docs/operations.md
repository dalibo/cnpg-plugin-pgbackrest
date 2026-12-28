---
sidebar_position: 5
---

import CodeBlock from '@theme/CodeBlock';
import Secret from '!!raw-loader!../../examples/secret.yaml';
import Stanza from '!!raw-loader!../../examples/stanza.yaml';
import Cluster from '!!raw-loader!../../examples/cluster.yaml';
import ClusterRestored from '!!raw-loader!../../examples/cluster_restored.yaml';
import ClusterRestoredBackupID from '!!raw-loader!../../examples/cluster_restored_backupid.yaml';
import Backup from '!!raw-loader!../../examples/backup.yaml';
import ScheduleBackup from '!!raw-loader!../../examples/schedule_backup.yaml';
import StanzaAsync from '!!raw-loader!../../examples/stanza_async.yaml';
import PluginConfig from '!!raw-loader!../../examples/plugin_config.yaml';

# Operations

This page provides a guide on how to configure and manage your
PostgreSQL clusters using the pgBackRest CNPG plugin.

It covers essential administrative basic tasks, including creating a
cluster with a `S3` repository, performing on-demand or scheduled
backups, restoring, and customizing WAL archiving for asynchronous
performance.

:::note

To follow the instructions here, users need an up and running Kubernetes
cluster, kubectl command-line, and probably a text editor to modify YAML
configuration files.

To keep the documentation clear and consistent, all the examples below
reference a CNPG cluster named cluster-sample.

:::

## Create a Cluster with pgBackRest S3 repository

The `examples` directory contains several pre-configured manifests
designed to work with [`kind`](https://kind.sigs.k8s.io/) (Eg: the pull
policy is set to `Never`). These files may require modifications to run
on other types of Kubernetes clusters.

To use this plugin with a `Cluster`, CloudNativePG users must:

1.  Create a `Secret` named `pgbackrest-s3-secret` in the namespace of
    the PostgreSQL `Cluster`. This secret must contain the `key` and
    `secret-key` of the `s3` bucket.

    Example:

    <CodeBlock language="yaml">{Secret}</CodeBlock>

2.  Create a pgBackRest `stanza`

    <CodeBlock language="yaml">{Stanza}</CodeBlock>

    :::note

    The `s3Repositories` variable is a list. For Azure Blob Storage
    repositories, use the `azureRepositories` key instead. more
    information about the Azure Blob Storage can be found in the
    [configuration
    references](configuration#supported-repositories-types-s3-and-azure).
    Both storage types can be configured at the same time if needed. You
    can then select the repository to which your backup will be
    performed. By default:

    - the first repository is selected for backup;
    - WAL archiving always occurs on all repositories.

    :::

3.  Create the `PluginConfig` resource before creating the `Cluster`:

    ``` console
    kubectl apply -f examples/plugin_config.yaml
    ```

    Run this command from the repository root. The sample `Cluster`
    references the `sample-pluginconfig` resource, so it must exist in
    the same namespace before the `Cluster` is created. Adapt the
    resource requirements and storage class in the manifest to your
    environment.

    Example:

    <CodeBlock language="yaml">{PluginConfig}</CodeBlock>

4.  Create the PostgreSQL `Cluster` and adapt the manifest by:

    - adding the plugin definition `pgbackrest.dalibo.com` under the
      `plugins` entry;
    - referencing the pgBackRest `stanza` resource with `stanzaRef`.

    Example:

    <CodeBlock language="yaml">{Cluster}</CodeBlock>

If it runs without errors, the `Pod` dedicated to the PostgreSQL
`Cluster` should have now two containers. One for the `postgres` service
(which is the default setup), an other one for the pgbackrest plugin,
named `pgbackrest-plugin`. The injected container now holds the
responsibility for archiving the WALs and triggering backups when a
backup request is made.

## Backup a Cluster

There are two ways to backup a PostgreSQL Cluster with this plugin
through the CloudNativePG operator:

- One shot backup, equivalent to running it by hand but through a
  `Backup` object definition;
- With `Scheduled Backup` object, equivalent to defining a crontab entry
  to run a backup periodically.

Whatever the kind of backup, users can list and see them with the
appropriate `kubectl` command:

``` console
kubectl get backups.postgresql.cnpg.io
```

### On-demand backup

Backup can be requested through a `Backup` object, using the default
CloudNativePG CRD `Backup` definition. The pgbackrest plugin can be
specified when declaring the `Backup` object. The `method` should be set
to `plugin` and the `pluginConfiguration.name` field to
`pgbackrest.dalibo.com`.

Here is a full example of a backup definition using the pgBackRest
plugin:

<CodeBlock language="yaml">{Backup}</CodeBlock>

It's also possible to use the `cnpg` plugin for `kubectl` to perform
your backup:

``` console
kubectl cnpg backup cluster-sample -m plugin --plugin-name pgbackrest.dalibo.com
```

When performing a backup, you can choose the repository to which to push
it. To do this, you need to define the `selectedRepository` key using
the number of the repository, according to its position in the list of
configured repositories. For example, to use the first repository:

``` yaml
[...]
  pluginConfiguration:
    name: pgbackrest.dalibo.com
    parameters:
      selectedRepository: "1"
```

Or with the `cnpg` plugin:

``` console
kubectl cnpg backup cluster-sample -m plugin --plugin-name pgbackrest.dalibo.com \
  --plugin-parameters selectedRepository=1
```

### Scheduled backup

A scheduled backup uses almost the same definition as a one-shot backup.
Only the kind should be changed to `ScheduledBackup`. When using this
object, the schedule field (with a `crontab`-like annotation) should
also be defined under the specification (`spec`).

Here is a full example of a scheduled backup definition using the
pgBackRest plugin:

<CodeBlock language="yaml">{ScheduleBackup}</CodeBlock>

### Backup from a standby

Enable `backupStandby: "true"` in the Dalibo plugin parameters. Configure a
CloudNativePG-managed Service named `<cluster-name>-dalibo-backup` with the
`rw` selector. CloudNativePG follows the current primary and includes the
Service name in the server certificate.

Set `spec.backup.target: prefer-standby` on your Cluster, or `spec.target:
prefer-standby` on an individual Backup. The plugin runs the backup on the
instance CloudNativePG selects. If a standby is selected, pgBackRest requires
both the local standby and the current primary on TCP port 8433. The primary
coordinates the backup and the standby supplies the bulk of the data.

```yaml
spec:
  backup:
    target: prefer-standby
  managed:
    services:
      additional:
        - selectorType: rw
          serviceTemplate:
            metadata:
              name: cluster-sample-dalibo-backup
            spec:
              ports:
                - name: pgbackrest
                  port: 8433
                  targetPort: 8433
  plugins:
    - name: pgbackrest.dalibo.com
      isWALArchiver: true
      parameters:
        stanzaRef: stanza-sample
        pluginConfigRef: sample-pluginconfig
        backupStandby: "true"
```

Allow port 8433 only between pods of the same PostgreSQL cluster. The TLS server
authenticates the cluster's replication certificate and authorizes it for the
configured stanza. Set the option on clusters with their own client CA. Keep WAL
archiving active so pgBackRest can verify the WAL required by each backup.

Check the completed Backup's plugin metadata for `backupSource` and `backupPod`.
For a planned switchover, wait for CloudNativePG to report a stable primary before
requesting the next backup.

## Restore a Cluster

To restore a `Cluster` from a backup, create a new `Cluster` that
references the `Stanza` containing the backup. Below is an example:

<CodeBlock language="yaml">{ClusterRestored}</CodeBlock>

When using the recovery options, the `recoveryTarget` can be specified
to perform point-in-time recovery using a specific strategy (based on
time, LSN, etc.). If it is not specified, the recovery will continue up
to the latest available WAL.

<CodeBlock language="yaml">{ClusterRestoredBackupID}</CodeBlock>

If no specific backup (BackupID) is specified, the plugin lets
pgBackRest automatically choose the optimal backup using its standard
algorithm. For more details, see the [pgBackRest restore
documentation](https://pgbackrest.org/command.html#command-restore).

## WAL Archiving customization and async mode

WAL archiving can be customized through the `Stanza` CRD. It is possible
to define the WAL archiving strategy (e.g. [using the `asynchronous`
mode](https://pgbackrest.org/configuration.html#section-archive/option-archive-async))
as well as configure the `pgbackrest` queue size.

<CodeBlock language="yaml">{StanzaAsync}</CodeBlock>

To configure asynchronous mode, users must explicitly enable it using
the following two configuration options: archive.async: enables
asynchronous WAL archiving mode (push/pull supported depending on
configuration) processMax: defines the maximum number of parallel
pgBackRest processes used for WAL processing

When asynchronous mode is enabled, the plugin will automatically request
a PersistentVolumeClaim (PVC) to let pgBackRest store spool data. This
PVC is used for transient WAL data buffering and is managed specifically
for asynchronous processing workloads.

## Stanza Consideration

We chose to adhere to the concepts of the pgBackRest project, especially
regarding the scope of a `Stanza` object.

As stated in the
[documentation](https://pgbackrest.org/user-guide.html#quickstart/configure-stanza),
a *stanza* is specific to a PostgreSQL Cluster.

> A stanza is the configuration for a PostgreSQL database cluster that
> defines where it is located, how it will be backed up, archiving
> options, etc.

Therefore, you will need to create as many `Stanza` objects as you have
deployed `Cluster`.

### Stanza Initialization (or create-stanza operation)

Stanzas are initialized when archiving the first WAL. Since the stanza
initialization state is tracked internally, restarting the sidecar
container will cause the `pgbackrest create-stanza` command to run
again.

Adding a new repository to a stanza can require running the
`create-stanza` command again. Currently, this is not done
automatically. Restarting the `pgbackrest-plugin` container will launch
the create-stanza command.
