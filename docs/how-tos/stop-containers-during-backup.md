---
title: Stop containers during backup
layout: default
parent: How Tos
nav_order: 1
---

# Stop containers during backup

{: .note }
In case you are running Docker in Swarm mode, [dedicated documentation](./use-with-docker-swarm.html) on service and container restart applies.

In many cases, it will be desirable to stop the services that are consuming the volume you want to backup in order to ensure data integrity.
This image can automatically stop and restart containers and services.
By default, any container that is labeled `backup-volume.stop-during-backup=true` will be stopped before the backup is being taken and restarted once it has finished.

In case you need more fine grained control about which containers should be stopped (e.g. when backing up multiple volumes on different schedules), you can set the `BACKUP_STOP_DURING_BACKUP_LABEL` environment variable and then use the same value for labeling:

```yml
version: '3'

services:
  app:
    # definition for app ...
    labels:
      - backup-volume.stop-during-backup=service1

  backup:
    image: enigmacurry/backup-volume:v2
    environment:
      BACKUP_STOP_DURING_BACKUP_LABEL: service1
    volumes:
      - data:/backup/my-app-backup:ro
      - /var/run/docker.sock:/var/run/docker.sock:ro

volumes:
  data:
```

## Waiting for restarted containers to be ready

Stopping a container and starting it again does not mean the application
inside it is ready to serve requests. After restarting what it stopped, the
backup waits for restarted containers that define a Docker healthcheck to
report `healthy` before it starts copying the archive to storage. This matters
when the backup target is itself one of the labeled containers, such as a
local MinIO server or WebDAV service.

The wait is bounded by `BACKUP_RESTART_READY_TIMEOUT` (default `2m`; set it to
`0s` to disable the wait). If the timeout expires, the unready containers are
logged and the copy still proceeds so an unrelated unhealthy service does not
discard a completed archive. A container without a healthcheck is only waited
on until Docker reports it running. Give any service that must be ready before
the copy a readiness healthcheck. For example, MinIO exposes
`/minio/health/ready`.

## If a backup is interrupted

Before stopping a container (or scaling down a Swarm service), the backup
records it in a state file under `BACKUP_STATE_DIR` (default
`/var/lib/backup-volume`). If the backup process is killed hard (OOM, `SIGKILL`,
host reboot) before it can restart what it stopped, the next start of the
backup container reads that record and restarts anything that is still
stopped. This reconciliation always runs; there is nothing to enable.

Mount a volume at `/var/lib/backup-volume` so the record survives recreation
of the backup container:

```yml
services:
  backup:
    image: enigmacurry/backup-volume:v2
    volumes:
      - backup_state:/var/lib/backup-volume
      # ... other volumes ...

volumes:
  backup_state:
```

Graceful stops (`docker stop`, `SIGTERM`) do not need this: the running backup
finishes its restart step before exiting.

If the backup container itself is stopped and never started again, nothing
can restart the labeled containers from inside it. Start them manually:

```sh
docker ps -a --filter label=backup-volume.stop-during-backup=true --filter status=exited
docker start <container id>
```
