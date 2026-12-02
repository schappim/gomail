package cli

import (
	"fmt"
	"strings"

	"gomail/internal/compose"
	"gomail/internal/model"
	"gomail/internal/smtpsend"
)

// sentRecipients lists who a sent message went to, by header.
type sentRecipients struct {
	To  []string `json:"to"`
	Cc  []string `json:"cc"`
	Bcc []string `json:"bcc"`
}

// sentJSON is what every sending command reports.
type sentJSON struct {
	Sent       bool           `json:"sent"`
	ID         string         `json:"id"`         // Gmail id of the copy in Sent ("" if it couldn't be found)
	MessageID  string         `json:"message_id"` // RFC 5322 Message-ID, no <>
	ThreadID   string         `json:"thread_id"`
	Profile    string         `json:"profile"`
	From       string         `json:"from"`
	Recipients sentRecipients `json:"recipients"`
	Subject    string         `json:"subject"`
	DraftID    string         `json:"draft_id"` // the draft that was sent, now deleted
	Warning    string         `json:"warning,omitempty"`
}

func emails(list []model.Address) []string {
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, a.Email)
	}
	return out
}

// checkSendAs refuses a From address that isn't the active profile's own
// address or one of its send-as aliases. Gmail would rewrite such a From to
// the account address, so the message would not go out as written.
func (a *app) checkSendAs(email string) error {
	if a.isSelf(email) {
		return nil
	}
	p, err := a.profile()
	if err != nil {
		return err
	}
	return fmt.Errorf("can't send from %s: profile %s only sends as %s (nothing was sent)",
		email, a.profileKey, strings.Join(p.Addresses(), ", "))
}

// prepareDraft readies a saved draft's raw message for sending and checks
// that this profile may send as its From address.
func (a *app) prepareDraft(raw []byte) (*compose.Outgoing, error) {
	out, err := compose.PrepareForSend(raw)
	if err != nil {
		return nil, err
	}
	if err := a.checkSendAs(out.From.Email); err != nil {
		return nil, err
	}
	return out, nil
}

// sendDraft is the one path every sending command takes: it submits a saved
// draft (prepared by prepareDraft) over SMTP, finds the copy Gmail filed in
// Sent, and then deletes the draft. If the submission fails the draft is left as
// it was. Problems after the message has gone are reported as a warning, not
// an error, so the caller never retries a message that was sent.
func (a *app) sendDraft(draft *model.MessageSummary, out *compose.Outgoing) (*sentJSON, error) {
	sc, err := a.smtpConfig()
	if err != nil {
		return nil, err
	}
	p, err := a.profile()
	if err != nil {
		return nil, err
	}
	if err := smtpsend.Send(sc, p.Email, out.Recipients, out.Raw); err != nil {
		return nil, fmt.Errorf("not sent; draft %s is still in Drafts: %w", draft.ID, err)
	}
	res := &sentJSON{
		Sent: true, MessageID: out.MessageID, ThreadID: draft.ThreadID, Profile: a.profileKey,
		From:       out.From.Email,
		Recipients: sentRecipients{To: emails(out.To), Cc: emails(out.Cc), Bcc: emails(out.Bcc)},
		Subject:    draft.Subject, DraftID: draft.ID,
	}
	c, err := a.imap()
	if err != nil {
		res.Warning = fmt.Sprintf("sent, but draft %s was not removed: %v", draft.ID, err)
		return res, nil
	}
	// Only delete the draft once the Sent copy is seen to be a different
	// message, so the draft is never the last copy of what was sent.
	sum, err := c.FindSent(out.MessageID)
	switch {
	case err != nil:
		res.Warning = fmt.Sprintf("sent, but no copy turned up in Sent, so draft %s was kept: check Sent (search rfc822msgid:%s) before deleting it; do not send it again: %v", draft.ID, out.MessageID, err)
		return res, nil
	case sum.ID == draft.ID:
		res.Warning = fmt.Sprintf("sent, but Gmail filed the draft itself as the sent message, so draft %s was kept", draft.ID)
		return res, nil
	}
	res.ID, res.ThreadID = sum.ID, sum.ThreadID
	if err := c.DeleteDraft(draft.ID); err != nil {
		res.Warning = fmt.Sprintf("sent, but draft %s could not be deleted: %v", draft.ID, err)
	}
	return res, nil
}

func (a *app) printSent(res *sentJSON) error {
	if a.jsonOut {
		return a.printJSON(res)
	}
	all := append(append(append([]string{}, res.Recipients.To...), res.Recipients.Cc...), res.Recipients.Bcc...)
	id := res.ID
	if id == "" {
		id = "Message-ID <" + res.MessageID + ">"
	}
	a.printf("Sent to %s: %s (thread %s)\n", strings.Join(all, ", "), id, res.ThreadID)
	if res.Warning != "" {
		a.note("warning: %s", res.Warning)
	}
	return nil
}
