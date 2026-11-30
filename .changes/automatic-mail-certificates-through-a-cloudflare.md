---
type: added
---
Automatic mail certificates through a Cloudflare API token in `Admin → Mail`

- With the token, Orbit adds the DNS-01 TXT record itself and renews the certificate without port 80, also behind Coolify or Traefik
