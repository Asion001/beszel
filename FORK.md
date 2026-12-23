# Asion001/beszel

A fork of [henrygd/beszel](https://github.com/henrygd/beszel) with these additions:

- **Container State alert.** Notifies when a running Docker/Podman container
  exits, stops (or disappears from the agent's list), keeps restarting, is
  paused or is dead, with a log excerpt when available, and again when it runs
  normally. Containers already stopped when the alert is created are ignored
  until they run again. A container that is gone for 24 hours after being
  reported is forgotten. Set the duration to 2+ minutes to skip short restarts
  such as `docker compose up` recreating a container.

`main` is merged with upstream daily by
[.github/workflows/sync-upstream.yml](.github/workflows/sync-upstream.yml).

The hub image `ghcr.io/asion001/beszel:latest` is built by
[.github/workflows/fork-hub-image.yml](.github/workflows/fork-hub-image.yml) on
every push to `main` and after every sync that merged upstream commits.
