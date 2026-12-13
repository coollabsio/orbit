package config

import (
	"strconv"
	"strings"
)

// RedactedLines is InstanceConfig::redacted_lines (D10, for `orbit config show`): the instance settings that the
// environment sets, with every secret as [REDACTED].
func (c InstanceConfig) RedactedLines() []string {
	var lines []string
	push := func(key, value string) { lines = append(lines, key+"="+value) }
	if c.RegistrationOpen != nil {
		push(openRegistration, strconv.FormatBool(*c.RegistrationOpen))
	}
	if c.BackupSchedule != nil {
		push(automaticBackups, string(*c.BackupSchedule))
	}
	if smtp := c.SMTP; smtp != nil {
		push(smtpHost, smtp.Host)
		push(smtpPort, strconv.Itoa(int(smtp.Port)))
		push(smtpSecurity, string(smtp.Security))
		if smtp.Username != "" {
			push(smtpUsername, smtp.Username)
		}
		if smtp.Password != nil {
			push(smtpPassword, "[REDACTED]")
		}
		push(smtpFrom, smtp.FromAddress)
		if smtp.FromName != "" {
			push(smtpFromName, smtp.FromName)
		}
	}
	if s3 := c.S3; s3 != nil {
		push(s3Endpoint, s3.Endpoint)
		push(s3Region, s3.Region)
		push(s3Bucket, s3.Bucket)
		push(s3Prefix, s3.Prefix)
		push(s3AccessKeyID, s3.AccessKeyID)
		push(s3SecretAccessKey, "[REDACTED]")
		push(s3PathStyle, strconv.FormatBool(s3.PathStyle))
	}
	if c.AttachmentsInS3 != nil {
		push(s3Attachments, strconv.FormatBool(*c.AttachmentsInS3))
	}
	if c.BackupsInS3 != nil {
		push(s3Backups, strconv.FormatBool(*c.BackupsInS3))
	}
	if c.S3KeepDeletedDays != nil {
		push(s3KeepDeletedDays, strconv.FormatUint(uint64(*c.S3KeepDeletedDays), 10))
	}
	if c.ImageProxyFetches != nil {
		push(imageProxyFetches, strconv.FormatUint(uint64(*c.ImageProxyFetches), 10))
	}
	for _, client := range []struct {
		config         *OAuthClientConfig
		idKey, private string
	}{{c.Google, googleClientID, googleSecret}, {c.GitHub, githubClientID, githubSecret}} {
		if client.config != nil {
			push(client.idKey, client.config.ClientID)
			push(client.private, "[REDACTED]")
		}
	}
	if oidc := c.OIDC; oidc != nil {
		push(oidcIssuer, oidc.Issuer)
		push(oidcClientID, oidc.Client.ClientID)
		push(oidcClientSecret, "[REDACTED]")
		push(oidcDisplayName, oidc.DisplayName)
	}
	if c.OIDCProvision != nil {
		push(oidcProvision, strconv.FormatBool(*c.OIDCProvision))
	}
	if p := c.FramePolicy; p != nil {
		if p.Mode == "listed" {
			push(frameOrigins, strings.Join(p.Origins, ","))
		} else {
			push(frameOrigins, p.Mode)
		}
	}
	c.Calls.redactedLines(push)
	if c.KlipyAPIKey != nil {
		push(klipyAPIKey, "[REDACTED]")
	}
	return lines
}
