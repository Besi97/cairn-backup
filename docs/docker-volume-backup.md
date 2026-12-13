# Back up a Docker volume or bind directory

Run Cairn on the Docker host with access to its local Unix socket. A Unix
socket can be forwarded or mounted from another machine: it does **not** prove
that Docker resolves bind paths on the same filesystem. Before enabling this
feature, verify that the daemon is trusted and resolves every bind source, repository,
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
          - type: docker_stop
            containers: ["application", "worker"]
      - tasks:
          - type: docker_volume_backup
            repository: backup
            volume: application-data
            archive_prefix: application
            exclude: ["*.tmp"]
    finally:
      - type: docker_restart_stopped
```

Use an existing named volume, or replace `volume` with
`bind_source: /srv/application/data`. Exactly one is required. Bind sources
must be existing absolute directories, without symlink components (including
parent directories), commas or newlines. Relative paths and `~` are not expanded.
Missing paths are rejected, not created. Symlinks inside the directory retain
normal Borg semantics: links are archived, not followed.

By default the helper uses the official
`ghcr.io/besi97/cairn-backup:v<VERSION>` image matching the running Cairn
release, never `latest`. Development or unversioned builds must set `image`
explicitly. Set `image` to override the default with a trusted compatible
Cairn image, including a digest-pinned image; it must support the same helper
protocol. Exactly one of `archive_prefix` and `archive_name` is required.
`lock_wait` and `exclude` have the same meaning as for a normal backup. Multiple
Docker backups can run in one stage; each uses one source and one repository.
Borg still handles repository and cache lock contention.
The source root is archived as `.`; no other workflow tasks are sent to the helper.
The source is mounted read-only, without a staging copy.

Bind backups require Docker CLI and Engine 25+, API 1.44+, and a Linux daemon
kernel 5.12+. The backup task checks the selected daemon before creating a helper and
rejects unsupported or unverifiable versions (including an older
`DOCKER_API_VERSION` override). Read-only bind mounts in these helpers use
`bind-recursive=readonly,bind-propagation=rprivate`: existing submounts are
included read-only, never silently writable or omitted. Docker/runtime rejection
fails the task with normal cleanup; version checks cannot prove runtime support.
## Stop and restart containers

Use `docker_stop` in an earlier stage to stop containers before backup. Select
either a list of up to 16 `containers` (names or IDs), a `volume`, or a
`bind_source`. Mount discovery runs when the stop task executes and includes
both read-only and read-write consumers. Cairn skips containers observed
paused or stopped. Use at most one stop task per stage and keep it in a
different stage from Docker backups. Multiple stop stages share one ledger
and deduplicate by Docker ID.

Workflows with stops require exactly one `docker_restart_stopped` in `finally`.
It takes no arguments. After ordinary stages and `on_failure` cleanup, it
restarts only containers this run confirmed it stopped, provided this workflow's
helpers are confirmed gone. After a partial stop failure or graceful cancellation it
can still restart confirmed targets; unconfirmed actions require manual
recovery. Restart attempts have a 10-second deadline each, with a 30-second
budget for the restart task. Cleanup failures are reported separately from
the workflow's main outcome.

Schedule workflows that share an application, volume, or bind source so they
do not overlap when coordinating stops. Different workflows can run at the
same time, and restart does not check for live or uncertain helpers from other
workflows.

**This is not a snapshot:** other containers, host processes, or external
actors can still start or restart containers, write to the volume, or change
mounts and container state after discovery or during the backup, including
unpausing a skipped consumer. For both explicit and automatic stops, state
checks and Docker stop requests are not atomic. Docker may report a successful
stop even if another actor already stopped the container; Cairn may then restart
it. If another actor pauses a container after the final check, Docker stop may
resume and stop it. **Coordinate stack state changes during backup**, and arrange
application-level quiescence if required.

Run `cairn volume consumers application-data` to list attached containers,
including stopped containers, with their state, mount mode and destination.
For a bind directory, use `cairn volume consumers --bind-source /srv/application/data`.
Bind discovery includes mounts of the directory, its parents and its children
(including file mounts), but not similarly named siblings. Relevant daemon
source paths must be accessible through the same shared filesystem and have no
symlink components; an overlapping alias is rejected rather than silently followed.
Unrelated inaccessible paths do not fail discovery.
In the TUI, select a Docker backup or mount-based stop task and press `v` to discover consumers in its
inspector. Discovery requires Docker access through a local Unix socket.
Results are a momentary view, not a lock or consistency guarantee; containers
and mounts may change immediately afterward. Discovery neither stops containers
nor prevents backing up a shared volume. A failure does not establish that the
volume has no consumers.

The TUI confirmation shows backup sources and stop selectors, and waits for
point-in-time discovery previews or errors. Progress distinguishes discovery,
skipped paused consumers, stop requests that succeeded, and finally restart.
Helper removal remains part of the backup task.

Docker can automatically create a missing named volume during container
creation, including with `volume-nocopy`. Cairn inspects first, but this cannot
atomically prevent deletion and recreation between inspection and creation.
**Operators must not remove, prune, or recreate the selected volume during
backup.** If they do, the backup can contain an empty or wrong volume. Cairn
does not prevent this race.

Bind path checks also cannot prevent replacement, removal or symlink changes
between validation, discovery and mounting. `--mount` rejects a missing
daemon-side source rather than creating it, but it does not make validation
atomic. Keep source paths stable and coordinate outside writers and Docker
state changes for the entire task. The shared-path trust requirement applies
to the source directory too; remote contexts are not supported.

Local repositories are mounted read-write. Passphrase files and SSH identity
files are mounted read-only. SSH repositories require `identity_file` and the
host user's `~/.ssh/known_hosts`; host keys are checked strictly. Agent
forwarding, `BORG_PASSCOMMAND`, inherited passphrase descriptors, `BORG_RSH`
and `BORG_KEY_FILE` are rejected rather than interpreted inside the helper.
Borg keys, security state and cache directories are mounted from the host,
including explicit `BORG_KEYS_DIR`, `BORG_SECURITY_DIR`, and `BORG_CACHE_DIR`
paths. All Cairn processes coordinating the same configuration must use the
same persistent `XDG_STATE_HOME` (or home directory) and lock environment.
Keep that path stable. Cairn needs read access to the writable ancestors of
the resolved state directory so it can sync their directory entries. Ancestors
that Cairn can traverse but cannot write do not need read access.
Changing or unsetting that location can hide an existing intent. Non-Docker
workflows without a configured state location retain their previous behavior,
so they cannot discover markers left under a different environment.
The image is trusted with the volume, passphrase, SSH identity and client state.
The entire Borg keys directory is mounted **read-only**, not filtered by
repository, so the image can read unrelated keys. Use a dedicated account and
keys directory and a trusted, pinned image to limit exposure.

## Recovery after uncertain cleanup

**Before downgrading or running an older Cairn CLI, resolve any retained records
with the newer version.** Newer Cairn recognizes older per-workflow markers,
but older versions can miss newer per-helper records or the stop ledger.

An interrupted host or Docker failure can leave a helper running. Cairn fails
closed rather than starting the same workflow or a replacement agent while an
intent remains or cannot be inspected. Stop the affected agent and ensure no
other Cairn process is running the workflow. Use the same state environment as
the affected run: the state directory is `XDG_STATE_HOME` if absolute, otherwise
`$HOME/.local/state` (with an absolute `HOME`). Inspect its
`cairn-helper-intents/` directory. Each helper has its own marker and clears it
independently after Docker confirms removal. Plain-text `.intent` markers contain
the generated helper name. Older combined markers may also contain target
records and still block the workflow. The `.stops` ledger is version 1 JSON
and records IDs and states for Docker stop and restart requests. An
inaccessible, empty or incomplete marker may not identify all affected
containers. Never treat a partial name or ID as an identity.

States `stop_requested` and `restart_requested` mean the result is unknown,
not that the action succeeded or failed. `stopped` means Cairn recorded a
successful stop request, not proof that it caused the stop; `restarted` means
it recorded a successful restart request.
`not_stopped` means the stop command never started. Already stopped and paused
containers are not recorded as stop requests.
A crash between a Docker
action and its durable record can leave even the preceding state stale. Check
Docker and application state, including the actions of other actors, before
deciding what to do. Cairn never replays a stale marker automatically.

Use the exact Docker Unix socket from the affected run for **every** Docker
command during recovery. Set `socket` to that run's `DOCKER_HOST` value, or to
`unix:///var/run/docker.sock` if it was unset or empty. Pass
`docker --host "$socket"` explicitly; the shell's active Docker context can
point elsewhere. Keep the records if you cannot verify the daemon's identity.

Inspect a reliably identified helper with `docker --host "$socket" inspect NAME`.
Remove that exact container with `docker --host "$socket" rm -f NAME` if it
exists. Confirm all relevant helpers are gone before recovering stopped
containers. Only remove records after their helper or targets have been
investigated and safely recovered. If a marker cannot be read or the helper
cannot be identified, keep the marker. Check permissions, Cairn diagnostics,
and `docker --host "$socket" ps -a --no-trunc` to establish what happened.
Marker contents alone do not establish what Docker did. If Docker cannot be
contacted or absence cannot be established, do not remove the marker or restart
the workflow. Keep unrelated markers and containers intact.
