# Docker volume helper: implementation boundary

This package is a first, **not yet wired**, part of issue #193. It does not
enable Docker volume backups.

The proposed workflow task is `docker_volume_backup`, with `repository`,
`volume`, `image`, and the existing backup archive naming, exclusion and
`lock_wait` options. It backs up the root of one named volume, mounted read-only
at a fixed helper path. The host passes only the selected prepared backup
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
workflow name, and generated container name. `Begin` is exclusive per workflow;
it does not queue. The caller must retain the marker unless Docker confirms the
container is absent. An existing marker means manual recovery, not an
automatic retry or deletion. Use a persistent XDG state directory shared by all
Cairn processes; runtime directories are not sufficiently durable.

Still required: agent-level startup checks across workflow markers, an
operator recovery procedure, safe credential and repository mounts, Docker
execution and cleanup, task/schema integration, and real Docker/Borg backup and
restore tests. The current package alone does not enforce any of these.
