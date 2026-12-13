# Docker volume helper: implementation boundary

Workflow and agent entry points check durable markers, and the
`docker_volume_backup` task starts a guarded helper.

The workflow task is `docker_volume_backup`, with `repository`,
exactly one of `volume` or `bind_source`, `image`, and the existing backup archive
naming, exclusion and `lock_wait` options, and optional explicit `stop_containers`
or `auto_stop`. It backs up the root of one named volume or existing bind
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
The workflow guard matches its legacy marker and all its helper markers; the
agent guard covers all workflows in the configuration. Guards do not depend on
marker contents. A marker means manual recovery, not an automatic retry or
deletion. Use a persistent XDG state directory shared by all Cairn processes;
runtime directories are not sufficiently durable.

When stop targets are configured, one versioned marker belongs to the entire
task, including the helper and all resolved target IDs. Persist requested states
before Docker actions and confirmed states only after success. The task clears
the marker only after helper removal and all required restarts are confirmed;
ambiguous state is never replayed automatically.

A separate stop task can keep its own record under the same workflow guard.
Keep restart decisions at the workflow cleanup boundary, after sibling tasks
have returned and only when all relevant Docker work is confirmed stopped.
Each backup helper clears only its own record.

The helper lifecycle uses a Unix-socket daemon, sends the selected request over
stdin, and retains the marker whenever removal cannot be confirmed. See
`docs/docker-volume-backup.md` for access requirements and manual recovery.
