---
type: fixed
---
Refused requests (`HTTPS required`) and a failed container health check when `ORBIT_BIND` is `::`

- Orbit reads an IPv4 client of an IPv6 listener (`::ffff:172.18.0.3`) as its IPv4 address, so `ORBIT_TRUSTED_PROXIES` matches it. The same applies to the addresses in `X-Forwarded-For` and to proxies listed as `::ffff:a.b.c.d`
- The health probes `/health/live` and `/health/ready` answer without HTTPS, so the check works whatever `ORBIT_TRUSTED_PROXIES` lists
