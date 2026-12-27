//go:build tincan_record

package wake

import "net/url"

// WebhookSecrets lists what an answer to a webhook may echo of t and its
// address u, as the relay's own logs treat it.
func WebhookSecrets(t Target, u *url.URL) []string { return webhookSecrets(t, u) }

// SecretForms is sec in every spelling the relay looks for in an answer.
func SecretForms(sec string) []string { return secretForms(sec) }
