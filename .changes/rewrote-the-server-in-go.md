---
type: maintenance
---
Rewrote the server in Go

- The image keeps the same environment variables, volumes, ports, migrations and backups, so an upgrade needs no manual step, and a rollback to 0.5.1 is an image tag change
- `RUST_LOG` reads a bare level and directives for Orbit modules, such as `orbit_server=debug`; directives for other modules change nothing
