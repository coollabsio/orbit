---
type: maintenance
---
Rewrote the server in Go

- The image keeps the same environment variables, volumes, ports, migrations and backups, so an upgrade needs no manual step, and a rollback to 0.5.1 is an image tag change
