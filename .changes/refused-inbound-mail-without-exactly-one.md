---
type: security
---
Refused inbound mail without exactly one `From` header

- The SMTP server answers `550 5.7.1` to a message with no `From` header or more than one, as RFC 5322 requires one and DMARC cannot check a message without it
