# Back up a Docker named volume

Run Cairn on the Docker host with access to its local Unix socket. A Unix
socket can be forwarded or mounted from another machine: it does **not** prove
that Docker resolves bind paths on the same filesystem. Before enabling this
feature, verify that the daemon is trusted and resolves every repository,
credential, and client-state path to the same host files, then explicitly set
`CAIRN_DOCKER_TRUST_SHARED_PATHS=1` for Cairn. Do not set it for a forwarded
socket or an unverified Docker Desktop/remote daemon. The Docker
CLI and the selected Cairn image must be available there. The helper runs with
the host Cairn process's numeric UID and primary GID; that user must be able to
read the volume and access the repository and credentials. Supplementary groups
are not passed to the container; grant access through the primary GID or UID.
Docker access is
privileged: only grant it to trusted users.

```yaml
version: 1
repositories:
  backup:
    location: /srv/borg/repository
    passphrase_file: /etc/cairn/repository-passphrase
workflows:
  volumes:
    cron: "0 3 * * *"
    stages:
      - tasks:
          - type: docker_volume_backup
            repository: backup
            volume: application-data
            archive_prefix: application
            exclude: ["*.tmp"]
```

Use an existing named volume. By default the helper uses the official
`ghcr.io/besi97/cairn-backup:v<VERSION>` image matching the running Cairn
release, never `latest`. Development or unversioned builds must set `image`
explicitly. Set `image` to override the default with a trusted compatible
Cairn image, including a digest-pinned image; it must support the same helper
protocol. Exactly one of `archive_prefix` and `archive_name` is required.
`lock_wait` and `exclude` have the same meaning as for a normal backup. The
same stage may contain at most one Docker volume task; use separate stages.
The volume root is archived as `.`; no other workflow tasks are sent to the helper.
The volume is mounted read-only, without stopping containers or making a
staging copy. **This is not a snapshot:** concurrent writes can produce
inconsistent files or application data. Arrange application-level quiescence
separately if consistency requires it.

Run `cairn volume consumers application-data` to list attached containers,
including stopped containers, with their state, mount mode and destination.
In the TUI, select the volume task and press `v` to discover consumers in its
inspector. Discovery requires Docker access through a local Unix socket.
Results are a momentary view, not a lock or consistency guarantee; containers
and mounts may change immediately afterward. Discovery neither stops containers
nor prevents backing up a shared volume. A failure does not establish that the
volume has no consumers.

The TUI task inspector shows configured settings. The start confirmation shows
the volume, repository, prepared image and archive. Progress identifies the
volume task; helper cleanup is part of that task, not a separate `finally`
task or progress event.
Removal can fail or be uncertain; use the CLI for diagnostics and recovery.
When Cairn detects a potentially retained helper intent, the TUI completion
message points to the recovery steps below, including after cancellation.

Docker can automatically create a missing named volume during container
creation, including with `volume-nocopy`. Cairn inspects first, but this cannot
atomically prevent deletion and recreation between inspection and creation.
**Operators must not remove, prune, or recreate the selected volume during
backup.** If they do, the backup can contain an empty or wrong volume. Cairn
does not prevent this race.

Local repositories are mounted read-write. Passphrase files and SSH identity
files are mounted read-only. SSH repositories require `identity_file` and the
host user's `~/.ssh/known_hosts`; host keys are checked strictly. Agent
forwarding, `BORG_PASSCOMMAND`, inherited passphrase descriptors, `BORG_RSH`
and `BORG_KEY_FILE` are rejected rather than interpreted inside the helper.
Borg keys, security state and cache directories are mounted from the host,
including explicit `BORG_KEYS_DIR`, `BORG_SECURITY_DIR`, and `BORG_CACHE_DIR`
paths. All Cairn processes coordinating the same configuration must use the
same persistent `XDG_STATE_HOME` (or home directory) and lock environment.
Changing or unsetting that location can hide an existing intent. Non-Docker
workflows without a configured state location retain their previous behavior,
so they cannot discover markers left under a different environment.
The image is trusted with the volume, passphrase, SSH identity and client state.
The entire Borg keys directory is mounted **read-only**, not filtered by
repository, so the image can read unrelated keys. Use a dedicated account and
keys directory and a trusted, pinned image to limit exposure.

## Recovery after uncertain cleanup

An interrupted host or Docker failure can leave a helper running. Cairn fails
closed rather than starting the same workflow or a replacement agent while an
intent remains or cannot be inspected. Stop the affected agent and ensure no
other Cairn process is running the workflow. Use the same state environment as
the affected run: the state directory is `XDG_STATE_HOME` if absolute, otherwise
`$HOME/.local/state` (with an absolute `HOME`). Inspect its
`cairn-helper-intents/` directory. A complete marker contains the generated
container name; an inaccessible, empty or incomplete marker may not identify
the helper. Never treat a partial name as an identity.

For a reliably identified helper, use `docker inspect` and remove that exact
container with `docker rm -f NAME` if it exists. Only remove its marker after
Docker confirms the helper is absent. If the marker cannot be read or the
helper cannot be identified, keep the marker: investigate permissions, Cairn
diagnostics and Docker's container list (`docker ps -a --no-trunc`) to establish
what happened. A failed intent persistence occurs before helper creation for
that attempt, but marker contents alone do not establish its history. If Docker
cannot be contacted or absence cannot be established, do not remove the marker
or restart the workflow. Keep unrelated markers and containers intact.
