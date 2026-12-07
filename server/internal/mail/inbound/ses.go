package inbound

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"math/big"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/internal/serdejson"
)

// Amazon SES receiving: a receipt rule stores the message in S3 and publishes a notification to an
// SNS topic with an HTTPS subscription to Orbit. Orbit verifies the SNS signature with the
// certificate at SigningCertURL (which must be an SNS host), confirms the subscription, and reads
// the S3 object.
// https://docs.aws.amazon.com/sns/latest/dg/sns-verify-signature-of-message-verify-message-signature.html
// https://docs.aws.amazon.com/ses/latest/dg/receiving-email-notifications-contents.html

// SnsMessageKind names the variant of an SnsMessage.
type SnsMessageKind uint8

const (
	SubscriptionConfirmation SnsMessageKind = iota
	Notification
)

// SnsMessage is an SNS message to verify (call VerifySns before using it): a subscription
// confirmation (SubscribeURL) or an SES notification (Ses).
type SnsMessage struct {
	Kind         SnsMessageKind
	SubscribeURL string      // SubscriptionConfirmation
	Ses          *SesReceipt // Notification
	TopicArn     string
	Signed       Signed
}

// Signed is what the SNS signature covers, and the signature.
type Signed struct {
	Text      string
	Signature []byte
	Version   string
	CertURL   string
	// Timestamp is the SNS Timestamp, as sent (RFC 3339, UTC).
	Timestamp string
}

// SesReceipt is an SES Received notification with an S3 action.
type SesReceipt struct {
	Bucket string
	Key    string
	// Recipients are the envelope recipients that the receipt rule matched.
	Recipients []string
	MailFrom   *string
	Spf        mail.ProviderSpf
}

// SnsWindowSecs is how old an SNS message may be: SNS retries an HTTP endpoint for about an hour by
// default.
const SnsWindowSecs int64 = 2 * 60 * 60

// SesFresh checks that the SNS Timestamp of message is within SnsWindowSecs of nowSecs, so a
// captured request cannot be sent again later. Check it after the signature, which covers the
// timestamp.
func SesFresh(message *SnsMessage, nowSecs int64) error {
	return FreshSigned(&message.Signed, nowSecs)
}

// FreshSigned is SesFresh for any SNS message.
func FreshSigned(signed *Signed, nowSecs int64) error {
	sent, ok := rfc3339Secs(signed.Timestamp)
	if !ok || absWrapping(nowSecs-sent) > SnsWindowSecs {
		return ErrReplay
	}
	return nil
}

// digits reads value[from:to] when it is all ASCII digits.
func digits(value string, from, to int) (int64, bool) {
	if to > len(value) {
		return 0, false
	}
	var n int64
	for i := from; i < to; i++ {
		c := value[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	return n, to > from
}

// daysFromCivil is the number of days from 1970-01-01 (Howard Hinnant's days_from_civil).
func daysFromCivil(year, month, day int64) int64 {
	if month <= 2 {
		year--
	}
	era := year / 400
	if year%400 < 0 {
		era-- // div_euclid
	}
	yearOfEra := year - era*400
	dayOfYear := (153*((month+9)%12)+2)/5 + day - 1
	dayOfEra := yearOfEra*365 + yearOfEra/4 - yearOfEra/100 + dayOfYear
	return era*146_097 + dayOfEra - 719_468
}

// rfc3339Secs reads the seconds since 1970 of a UTC timestamp YYYY-MM-DDTHH:MM:SS[.fff]Z. A byte 19 inside a
// multi-byte character gives nothing (a Replay).
func rfc3339Secs(value string) (int64, bool) {
	b := value
	if len(b) < 20 || !strings.HasSuffix(value, "Z") || b[4] != '-' || b[7] != '-' {
		return 0, false
	}
	if b[10] != 'T' || b[13] != ':' || b[16] != ':' {
		return 0, false
	}
	fraction := value[19 : len(value)-1]
	if fraction != "" {
		if fraction[0] != '.' {
			return 0, false
		}
		for i := 1; i < len(fraction); i++ {
			if fraction[i] < '0' || fraction[i] > '9' {
				return 0, false
			}
		}
	}
	year, ok1 := digits(value, 0, 4)
	month, ok2 := digits(value, 5, 7)
	day, ok3 := digits(value, 8, 10)
	hour, ok4 := digits(value, 11, 13)
	minute, ok5 := digits(value, 14, 16)
	second, ok6 := digits(value, 17, 19)
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6) {
		return 0, false
	}
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 60 {
		return 0, false
	}
	return daysFromCivil(year, month, day)*86_400 + hour*3_600 + minute*60 + second, true
}

// SnsEnvelope is an SNS message of any topic, before its signature is checked (VerifySigned).
type SnsEnvelope struct {
	// Kind is `Notification` or `SubscriptionConfirmation`.
	Kind string
	// Message is the notification's Message (for SES, a JSON document).
	Message      string
	SubscribeURL *string
	TopicArn     string
	Signed       Signed
}

// ParseEnvelope reads an SNS envelope (not yet verified): a Notification or a
// SubscriptionConfirmation, with the text its signature covers.
func ParseEnvelope(body []byte) (SnsEnvelope, error) {
	var kind, message, messageID, timestamp, topicArn, signature, signatureVersion, certURL string
	var subject, subscribeURL, token *string
	str := func(target *string) func(*serdejson.Decoder) error {
		return func(d *serdejson.Decoder) (err error) {
			*target, err = d.String()
			return err
		}
	}
	opt := func(target **string) func(*serdejson.Decoder) error {
		return func(d *serdejson.Decoder) (err error) {
			*target, err = d.OptString()
			return err
		}
	}
	d := serdejson.NewDecoder(body)
	err := d.Struct(
		serdejson.Field{Name: "Type", Decode: str(&kind)},
		serdejson.Field{Name: "Message", Decode: str(&message)},
		serdejson.Field{Name: "MessageId", Decode: str(&messageID)},
		serdejson.Field{Name: "Subject", Default: true, Decode: opt(&subject)},
		serdejson.Field{Name: "SubscribeURL", Default: true, Decode: opt(&subscribeURL)},
		serdejson.Field{Name: "Token", Default: true, Decode: opt(&token)},
		serdejson.Field{Name: "Timestamp", Decode: str(&timestamp)},
		serdejson.Field{Name: "TopicArn", Decode: str(&topicArn)},
		serdejson.Field{Name: "Signature", Decode: str(&signature)},
		serdejson.Field{Name: "SignatureVersion", Decode: str(&signatureVersion)},
		serdejson.Field{Name: "SigningCertURL", Decode: str(&certURL)},
	)
	if err == nil {
		err = d.End()
	}
	if err != nil {
		return SnsEnvelope{}, ErrMalformed("json")
	}
	decoded, ok := decodeStandardBase64(signature)
	if !ok {
		return SnsEnvelope{}, ErrUnauthorized
	}
	var text strings.Builder
	add := func(name, value string) {
		text.WriteString(name)
		text.WriteByte('\n')
		text.WriteString(value)
		text.WriteByte('\n')
	}
	orEmpty := func(value *string) string {
		if value == nil {
			return ""
		}
		return *value
	}
	switch kind {
	case "Notification":
		add("Message", message)
		add("MessageId", messageID)
		if subject != nil {
			add("Subject", *subject)
		}
		add("Timestamp", timestamp)
		add("TopicArn", topicArn)
		add("Type", kind)
	case "SubscriptionConfirmation":
		add("Message", message)
		add("MessageId", messageID)
		add("SubscribeURL", orEmpty(subscribeURL))
		add("Timestamp", timestamp)
		add("Token", orEmpty(token))
		add("TopicArn", topicArn)
		add("Type", kind)
	default:
		return SnsEnvelope{}, ErrMalformed("sns_type")
	}
	return SnsEnvelope{
		Kind:         kind,
		Message:      message,
		SubscribeURL: subscribeURL,
		TopicArn:     topicArn,
		Signed: Signed{
			Text:      text.String(),
			Signature: decoded,
			Version:   signatureVersion,
			CertURL:   certURL,
			Timestamp: timestamp,
		},
	}, nil
}

// ParseSns reads an SNS message (not yet verified).
func ParseSns(body []byte) (SnsMessage, error) {
	envelope, err := ParseEnvelope(body)
	if err != nil {
		return SnsMessage{}, err
	}
	if envelope.Kind == "SubscriptionConfirmation" {
		if envelope.SubscribeURL == nil {
			return SnsMessage{}, ErrMalformed("subscribe_url")
		}
		return SnsMessage{
			Kind:         SubscriptionConfirmation,
			SubscribeURL: *envelope.SubscribeURL,
			TopicArn:     envelope.TopicArn,
			Signed:       envelope.Signed,
		}, nil
	}
	receipt, err := sesReceipt(envelope.Message)
	if err != nil {
		return SnsMessage{}, err
	}
	return SnsMessage{Kind: Notification, Ses: &receipt, TopicArn: envelope.TopicArn, Signed: envelope.Signed}, nil
}

func sesReceipt(message string) (SesReceipt, error) {
	var notificationType, actionKind string
	var source, spfStatus, bucket, objectKey *string
	var receiptRecipients []string
	d := serdejson.NewDecoder([]byte(message))
	err := d.Struct(
		serdejson.Field{Name: "notificationType", Decode: func(d *serdejson.Decoder) (err error) {
			notificationType, err = d.String()
			return err
		}},
		serdejson.Field{Name: "mail", Decode: func(d *serdejson.Decoder) error {
			return d.Struct(serdejson.Field{Name: "source", Option: true, Decode: func(d *serdejson.Decoder) (err error) {
				source, err = d.OptString()
				return err
			}})
		}},
		serdejson.Field{Name: "receipt", Decode: func(d *serdejson.Decoder) error {
			return d.Struct(
				serdejson.Field{Name: "recipients", Default: true, Decode: func(d *serdejson.Decoder) (err error) {
					receiptRecipients, err = d.Strings()
					return err
				}},
				serdejson.Field{Name: "spfVerdict", Option: true, Decode: func(d *serdejson.Decoder) error {
					if null, err := d.Null(); null || err != nil {
						return err
					}
					return d.Struct(serdejson.Field{Name: "status", Decode: func(d *serdejson.Decoder) error {
						status, err := d.String()
						spfStatus = &status
						return err
					}})
				}},
				serdejson.Field{Name: "action", Decode: func(d *serdejson.Decoder) error {
					return d.Struct(
						serdejson.Field{Name: "type", Decode: func(d *serdejson.Decoder) (err error) {
							actionKind, err = d.String()
							return err
						}},
						serdejson.Field{Name: "bucketName", Option: true, Decode: func(d *serdejson.Decoder) (err error) {
							bucket, err = d.OptString()
							return err
						}},
						serdejson.Field{Name: "objectKey", Option: true, Decode: func(d *serdejson.Decoder) (err error) {
							objectKey, err = d.OptString()
							return err
						}},
					)
				}},
			)
		}},
	)
	if err == nil {
		err = d.End()
	}
	if err != nil {
		return SesReceipt{}, ErrMalformed("ses_notification")
	}
	if notificationType != "Received" || actionKind != "S3" {
		return SesReceipt{}, ErrMalformed("ses_s3_action")
	}
	mailFrom := address(source)
	verdict := mail.VerdictNone // GRAY is none, softfail or neutral: none of them can pass DMARC
	if spfStatus != nil {
		switch *spfStatus {
		case "PASS":
			verdict = mail.VerdictPass
		case "FAIL":
			verdict = mail.VerdictFail
		case "PROCESSING_FAILED":
			verdict = mail.VerdictTempError
		}
	}
	domain := ""
	if mailFrom != nil {
		if at := strings.LastIndexByte(*mailFrom, '@'); at >= 0 {
			domain = asciiLower((*mailFrom)[at+1:])
		}
	}
	if bucket == nil {
		return SesReceipt{}, ErrMalformed("bucket")
	}
	if objectKey == nil {
		return SesReceipt{}, ErrMalformed("object_key")
	}
	return SesReceipt{
		Bucket:     *bucket,
		Key:        *objectKey,
		Recipients: recipients(receiptRecipients),
		MailFrom:   mailFrom,
		Spf:        mail.ProviderSpf{Verdict: verdict, Domain: domain},
	}, nil
}

// VerifySns verifies the message's signature with the PEM certificate from its SigningCertURL (the
// caller fetched it after CertUrlOk). Version 1 is RSA with SHA-1, version 2 with SHA-256.
func VerifySns(message *SnsMessage, certPem []byte) error {
	return VerifySigned(&message.Signed, certPem)
}

// VerifySigned is VerifySns for any SNS message: the signature of signed with the PEM certificate.
// It accepts what ring accepts: a PKCS#1 v1.5 RSA signature, a 2048..8192-bit odd modulus
// and an odd exponent from 3 to 2^33-1.
func VerifySigned(signed *Signed, certPem []byte) error {
	der, ok := readPem(certPem)
	if !ok {
		return ErrUnauthorized
	}
	// x509-parser ignores bytes after the certificate
	var outer asn1.RawValue
	if _, err := asn1.Unmarshal(der, &outer); err != nil {
		return ErrUnauthorized
	}
	cert, err := x509.ParseCertificate(outer.FullBytes)
	if err != nil {
		return ErrUnauthorized
	}
	var spki struct {
		Algorithm asn1.RawValue
		PublicKey asn1.BitString
	}
	if rest, err := asn1.Unmarshal(cert.RawSubjectPublicKeyInfo, &spki); err != nil || len(rest) != 0 {
		return ErrUnauthorized
	}
	var digestInfo []byte
	var hash []byte
	switch signed.Version {
	case "1":
		sum := sha1.Sum([]byte(signed.Text))
		digestInfo = []byte{0x30, 0x21, 0x30, 0x09, 0x06, 0x05, 0x2b, 0x0e, 0x03, 0x02, 0x1a, 0x05, 0x00, 0x04, 0x14}
		hash = sum[:]
	case "2":
		sum := sha256.Sum256([]byte(signed.Text))
		digestInfo = []byte{0x30, 0x31, 0x30, 0x0d, 0x06, 0x09, 0x60, 0x86, 0x48, 0x01, 0x65, 0x03, 0x04, 0x02, 0x01, 0x05, 0x00, 0x04, 0x20}
		hash = sum[:]
	default:
		return ErrUnauthorized
	}
	if !verifyPkcs1(spki.PublicKey.Bytes, digestInfo, hash, signed.Signature) {
		return ErrUnauthorized
	}
	return nil
}

// readPem reads the first PEM block as x509-parser's Pem::read: any label, lines trimmed at the
// end and joined, strict base64; every line read must be UTF-8.
func readPem(input []byte) ([]byte, bool) {
	next := func() ([]byte, bool) {
		if len(input) == 0 {
			return nil, false
		}
		end := bytes.IndexByte(input, '\n') + 1
		if end == 0 {
			end = len(input)
		}
		line := input[:end]
		input = input[end:]
		return line, true
	}
	for {
		line, ok := next()
		if !ok || !utf8.Valid(line) {
			return nil, false
		}
		if !bytes.HasPrefix(line, []byte("-----BEGIN ")) {
			continue
		}
		parts := strings.Split(string(line), "-----")
		if len(parts) < 3 || parts[0] != "" {
			return nil, false
		}
		break
	}
	var body strings.Builder
	for {
		line, ok := next()
		if !ok || !utf8.Valid(line) {
			return nil, false
		}
		if bytes.HasPrefix(line, []byte("-----END ")) {
			break
		}
		body.WriteString(strings.TrimRightFunc(string(line), unicode.IsSpace))
	}
	return decodeStandardBase64(body.String())
}

// derValue reads one DER element with the given tag, with ring's rules (short form, or 0x81/0x82
// with a minimal length).
func derValue(input []byte, tag byte) (value, rest []byte, ok bool) {
	if len(input) < 2 || input[0] != tag {
		return nil, nil, false
	}
	length, offset := int(input[1]), 2
	switch {
	case input[1] < 0x80:
	case input[1] == 0x81:
		if len(input) < 3 || input[2] < 0x80 {
			return nil, nil, false
		}
		length, offset = int(input[2]), 3
	case input[1] == 0x82:
		if len(input) < 4 {
			return nil, nil, false
		}
		length, offset = int(input[2])<<8|int(input[3]), 4
		if length < 256 {
			return nil, nil, false
		}
	default:
		return nil, nil, false
	}
	if len(input)-offset < length {
		return nil, nil, false
	}
	return input[offset : offset+length], input[offset+length:], true
}

// derPositive reads a positive INTEGER as ring's der::positive_integer, without its leading zero.
func derPositive(input []byte) (value, rest []byte, ok bool) {
	value, rest, ok = derValue(input, 0x02)
	if !ok || len(value) == 0 {
		return nil, nil, false
	}
	if value[0] == 0 {
		if len(value) == 1 || value[1]&0x80 == 0 {
			return nil, nil, false // zero, or an unnecessary leading zero
		}
		value = value[1:]
	} else if value[0]&0x80 != 0 {
		return nil, nil, false // negative
	}
	return value, rest, true
}

// verifyPkcs1 checks an RSASSA-PKCS1-v1_5 signature as ring's RSA_PKCS1_2048_8192_*.
func verifyPkcs1(publicKey, digestInfo, hash, signature []byte) bool {
	sequence, rest, ok := derValue(publicKey, 0x30)
	if !ok || len(rest) != 0 {
		return false
	}
	nBytes, sequence, ok := derPositive(sequence)
	if !ok {
		return false
	}
	eBytes, sequence, ok := derPositive(sequence)
	if !ok || len(sequence) != 0 {
		return false
	}
	n := new(big.Int).SetBytes(nBytes)
	if len(nBytes) < 256 || n.BitLen() > 8192 || n.Bit(0) == 0 {
		return false
	}
	if len(eBytes) > 5 {
		return false
	}
	e := new(big.Int).SetBytes(eBytes)
	if e.Cmp(big.NewInt(3)) < 0 || e.Cmp(big.NewInt(1<<33-1)) > 0 || e.Bit(0) == 0 {
		return false
	}
	if len(signature) != len(nBytes) {
		return false
	}
	s := new(big.Int).SetBytes(signature)
	if s.Sign() == 0 || s.Cmp(n) >= 0 {
		return false
	}
	m := new(big.Int).Exp(s, e, n).FillBytes(make([]byte, len(nBytes)))
	expected := make([]byte, len(nBytes))
	expected[1] = 0x01
	padEnd := len(expected) - len(digestInfo) - len(hash) - 1
	for i := 2; i < padEnd; i++ {
		expected[i] = 0xff
	}
	copy(expected[padEnd+1:], digestInfo)
	copy(expected[padEnd+1+len(digestInfo):], hash)
	return bytes.Equal(m, expected)
}

// SnsUrlOk: `https://sns.<region>.amazonaws.com/…` with no user, port, query or fragment.
func SnsUrlOk(url string) bool {
	rest, ok := strings.CutPrefix(url, "https://")
	if !ok {
		return false
	}
	host := rest
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		host = rest[:end]
	}
	region, ok := strings.CutPrefix(host, "sns.")
	if !ok {
		return false
	}
	region, ok = strings.CutSuffix(region, ".amazonaws.com")
	if !ok || region == "" {
		return false
	}
	for i := 0; i < len(region); i++ {
		c := region[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return strings.HasPrefix(rest[len(host):], "/")
}

// CertUrlOk: an SNS signing certificate URL, a SnsUrlOk URL to a `.pem` file, with no query.
func CertUrlOk(url string) bool {
	return SnsUrlOk(url) && !strings.ContainsAny(url, "?#") && strings.HasSuffix(url, ".pem")
}
