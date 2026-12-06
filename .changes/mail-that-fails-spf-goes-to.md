---
type: changed
---
Mail that fails SPF goes to `Spam` when the sender domain has no DMARC policy

- A DMARC pass, for example through an aligned DKIM signature on forwarded mail, still keeps the message in the inbox
