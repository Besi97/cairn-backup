# Back up a Docker named volume

Run Cairn on the Docker host with access to its local Unix socket. The Docker
CLI and the specified Cairn image must be available there. The helper runs with
the host Cairn process's numeric UID and primary GID; that user must be able to
read the volume and access the repository and credentials. Docker access is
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
            image: ghcr.io/besi97/cairn-backup:YOUR_VERSION
            archive_prefix: application
            exclude: ["*.tmp"]
```

Use an existing named volume and a Cairn image built with the same helper
protocol. Exactly one of `archive_prefix` and `archive_name` is required.
`lock_wait` and `exclude` have the same meaning as for a normal backup. The
volume root is archived as `.`; no other workflow tasks are sent to the helper.
The volume is mounted read-only, without stopping containers or making a
staging copy. **This is not a snapshot:** concurrent writes can produce
inconsistent files or application data. Arrange application-level quiescence
separately if consistency requires it.

Local repositories are mounted read-write. Passphrase files and SSH identity
files are mounted read-only. SSH repositories require `identity_file` and the
host user's `~/.ssh/known_hosts`; host keys are checked strictly. Agent
forwarding, `BORG_PASSCOMMAND`, inherited passphrase descriptors, `BORG_RSH`
and `BORG_KEY_FILE` are rejected rather than interpreted inside the helper.
Borg keys, security state and cache directories are mounted from the host,
including explicit `BORG_KEYS_DIR`, `BORG_SECURITY_DIR`, and `BORG_CACHE_DIR`
paths. All Cairn processes coordinating the same configuration must use the
same persistent `XDG_STATE_HOME` (or home directory) and lock environment.

## Recovery after uncertain cleanup

An interrupted host or Docker failure can leave a helper running. Cairn fails
closed rather than starting the same workflow or a replacement agent while an
intent remains. Stop the affected agent and ensure no other Cairn process is
running the workflow. Inspect the files in
`${XDG_STATE_HOME:-$HOME/.local/state}/cairn-helper-intents/`; each contains
the generated container name. For each affected marker, use `docker inspect`
to verify the named container and remove that exact container with
`docker rm -f NAME` if it exists. Only after Docker confirms it is absent,
remove the corresponding marker file and restart Cairn. If Docker cannot be
contacted or its state is uncertain, do not remove the marker. Keep unrelated
markers and containers intact.
