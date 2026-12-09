package mailer

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The text of each email Orbit sends (mail::templates).

// Invitation: the subject is fixed and the body names only the workspace and, for a guest, its channels,
// cleaned up: the names come from users, and a name must not make the email say something Orbit does not.
func Invitation(to, workspace string, channels []string, url string) OutgoingEmail {
	var invited string
	if len(channels) == 0 {
		invited = "to join the workspace " + quotedName(workspace)
	} else {
		names := make([]string, len(channels))
		for i, name := range channels {
			names[i] = quotedName(name)
		}
		invited = fmt.Sprintf("as a guest to the channels %s of the workspace %s", strings.Join(names, ", "), quotedName(workspace))
	}
	return OutgoingEmail{
		To:      to,
		Subject: "You have been invited to Orbit",
		Body: fmt.Sprintf("You have been invited %s on Orbit.\n\nAccept the invitation:\n%s\n\n"+
			"The link expires in 7 days. If you did not expect this invitation, ignore this email.\n", invited, url),
	}
}

func quotedName(name string) string { return quoted(name, 60) }

// quoted is name on one line in quotes: without control, invisible or direction characters, at most maxChars
// characters long.
func quoted(name string, maxChars int) string {
	var visible strings.Builder
	for _, c := range name {
		switch {
		case c == 0x061C, c >= 0x200B && c <= 0x200F, c >= 0x202A && c <= 0x202E,
			c >= 0x2060 && c <= 0x2069, c == 0xFEFF:
			continue
		case c == '"':
			visible.WriteRune('\'')
		case unicode.IsControl(c):
			visible.WriteRune(' ')
		default:
			visible.WriteRune(c)
		}
	}
	words := strings.Join(strings.FieldsFunc(visible.String(), unicode.IsSpace), " ")
	short := words
	if utf8.RuneCountInString(words) > maxChars {
		short = string([]rune(words)[:maxChars]) + "…"
	}
	return `"` + short + `"`
}

// ImportFinished: a long import ended. summary comes from counts only.
func ImportFinished(to, source string, completed bool, workspace, summary, url string) OutgoingEmail {
	subject, outcome := fmt.Sprintf("Your %s import failed", source), "stopped with an error"
	if completed {
		subject, outcome = fmt.Sprintf("Your %s import is complete", source), "is complete"
	}
	return OutgoingEmail{
		To:      to,
		Subject: subject,
		Body: fmt.Sprintf("Your %s import into the workspace %s %s: %s.\n\nSee the result:\n%s\n",
			source, quotedName(workspace), outcome, summary, url),
	}
}

// ChatReport: a member reported a chat message. The message text is cleaned up and cut as a name is.
func ChatReport(to, workspace, reason, message, url string) OutgoingEmail {
	return OutgoingEmail{
		To:      to,
		Subject: "A chat message was reported on Orbit",
		Body: fmt.Sprintf("A member of the workspace %s reported a chat message.\n\nReason: %s\nMessage: %s\n\n"+
			"Workspace owners and admins can see the report and delete the message:\n%s\n",
			quotedName(workspace), reason, quoted(message, 300), url),
	}
}

// AdminAlert: a problem the instance admins must fix.
func AdminAlert(to, subject, message, url string) OutgoingEmail {
	return OutgoingEmail{
		To:      to,
		Subject: subject,
		Body: fmt.Sprintf("%s.\n\n%s\n\nOpen Orbit to fix it:\n%s\n\n"+
			"You get this email because you are an admin of this Orbit server. Orbit sends it again only "+
			"after the problem ended and came back.\n", subject, quoted(message, 600), url),
	}
}

func Registration(to, url string) OutgoingEmail {
	return OutgoingEmail{
		To:      to,
		Subject: "Finish creating your Orbit account",
		Body: fmt.Sprintf("Open this link to finish creating your Orbit account:\n%s\n\n"+
			"The link works once and expires in 60 minutes. If you did not ask for an account, ignore this email.\n", url),
	}
}

func Recovery(to, url string) OutgoingEmail {
	return OutgoingEmail{
		To:      to,
		Subject: "Reset your Orbit password",
		Body: fmt.Sprintf("Open this link to set a new Orbit password:\n%s\n\n"+
			"The link works once and expires in 30 minutes. If you did not ask for this, ignore this email; "+
			"your password stays the same.\n", url),
	}
}

// AdminRecovery: a recovery link an Orbit Cloud administrator sent from Admin → Users.
func AdminRecovery(to, url string) OutgoingEmail {
	return OutgoingEmail{
		To:      to,
		Subject: "Reset your Orbit password",
		Body: fmt.Sprintf("An Orbit administrator started a password reset for your account. Open this link to set a new "+
			"password:\n%s\n\n"+
			"The link works once and expires in 30 minutes. If you did not ask for this, contact support; "+
			"your password stays the same until the link is used.\n", url),
	}
}

// EmailSetByAdmin is sent to the new address when an Orbit Cloud administrator changes an account's email.
func EmailSetByAdmin(to string) OutgoingEmail {
	return OutgoingEmail{
		To:      to,
		Subject: "Your Orbit email was changed",
		Body: "An Orbit administrator set this address as the email of your account.\n\n" +
			"If you did not ask for this, contact support.\n",
	}
}

// TwoFactorReset is sent when an Orbit Cloud administrator turns off an account's two-step sign-in.
func TwoFactorReset(to string) OutgoingEmail {
	return OutgoingEmail{
		To:      to,
		Subject: "Two-step sign-in was turned off",
		Body: "An Orbit administrator turned off two-step sign-in for your account. If you did not ask for " +
			"this, contact support.\n",
	}
}

// EmailChange is sent to the new address of an email change.
func EmailChange(to, url string) OutgoingEmail {
	return OutgoingEmail{
		To:      to,
		Subject: "Confirm your new Orbit email",
		Body: fmt.Sprintf("Open this link to make this address the email of your Orbit account:\n%s\n\n"+
			"The link works once and expires in 60 minutes. If you did not ask for this, ignore this email.\n", url),
	}
}

// EmailChanged is sent to the old address once an email change is confirmed.
func EmailChanged(to, newEmail string) OutgoingEmail {
	return OutgoingEmail{
		To:      to,
		Subject: "Your Orbit email was changed",
		Body: fmt.Sprintf("The email of your Orbit account was changed to %s.\n\n"+
			"If this was not you, contact support right away.\n", newEmail),
	}
}

func Test(to string) OutgoingEmail {
	return OutgoingEmail{
		To:      to,
		Subject: "Orbit test email",
		Body: "Your Orbit mail settings work. Orbit can now send invitations, registration links and " +
			"password reset links.\n",
	}
}
