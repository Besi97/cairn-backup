# Docker volume helper: implementation boundary

Workflow and agent entry points check durable markers, and the
`docker_volume_backup` task starts a guarded helper.

The workflow task is `docker_volume_backup`, with `repository`,
exactly one of `volume` or `bind_source`, `image`, and the existing backup archive
naming, exclusion and `lock_wait` options. It backs up the root of one named volume or existing bind
directory, mounted read-only at a fixed helper path. The host passes only the selected prepared backup
operation, not the workflow or its other tasks, to the short-lived Cairn image.
The normal workflow and Borg repository locks remain authoritative.

The host resolves and mounts local repository and configured credential files
automatically. Remote repositories require strict SSH host-key checking. The
implementation must reject inherited passphrase descriptors and host-only
credential mechanisms that cannot be reproduced safely inside the helper,
rather than silently changing their meaning. Active writers can still produce
an inconsistent archive: a read-only mount is not a snapshot.

Before Docker can start a helper, its caller must hold the workflow lock and
persist a marker with `Store.Begin`, using the canonical configuration digest,
workflow name, and generated container name. The workflow checks for retained
markers once under its lock before dispatching tasks. Each `Begin` reserves its
own marker exclusively, so parallel helpers can persist and clear independently.
The workflow guard matches its legacy marker, all its helper markers and its
stop ledger; the agent guard covers all workflows in the configuration. Guards do not depend on
marker contents. A marker means manual recovery, not an automatic retry or
deletion. Use a persistent XDG state directory shared by all Cairn processes;
runtime directories are not sufficiently durable.

`docker_stop` tasks share one `.stops` record per run. Persist requested states
before Docker actions and confirmed states only after success. The explicit
`docker_restart_stopped` task checks for outstanding helper markers (including
legacy markers) before restarting confirmed stops. Each helper clears only its
own marker; the stop ledger is cleared only when no uncertain state or pending
restart remains. Cairn never replays retained records.

The helper lifecycle uses a Unix-socket daemon, sends the selected request over
stdin, and retains the marker whenever removal cannot be confirmed. See
`docs/docker-volume-backup.md` for access requirements and manual recovery.
