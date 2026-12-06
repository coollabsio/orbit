package mailroutes

import "github.com/coollabsio/orbit/server/internal/mailstore"

// Detail is detail: the text of a stable mail error code (for the public API's mail_refusal, D8a).
func Detail(code string) string { return detail(code) }

// NotReadyDetail is not_ready_detail (for the public API's mail_refusal, D8a).
func NotReadyDetail(reason mailstore.NotReadyReason) string { return notReadyDetail(reason) }
