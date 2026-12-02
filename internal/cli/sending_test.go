package cli

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gomail/internal/compose"
	"gomail/internal/config"
	"gomail/internal/model"
)

func sendingApp() *app {
	return &app{
		profileKey: "work",
		prof:       &config.Profile{Email: "me@example.com", Aliases: []string{"sales@example.com"}},
	}
}

func TestCheckSendAs(t *testing.T) {
	a := sendingApp()
	for _, ok := range []string{"me@example.com", "ME@Example.com", "sales@example.com"} {
		if err := a.checkSendAs(ok); err != nil {
			t.Errorf("checkSendAs(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"boss@example.com", "me@example.org", "me@example.com.evil.test", ""} {
		err := a.checkSendAs(bad)
		if err == nil {
			t.Errorf("checkSendAs(%q) should be refused", bad)
			continue
		}
		if !strings.Contains(err.Error(), "me@example.com, sales@example.com") || !strings.Contains(err.Error(), "nothing was sent") {
			t.Errorf("checkSendAs(%q) error doesn't say what is allowed: %v", bad, err)
		}
	}
}

// A draft whose From isn't this profile's is refused before anything is sent.
func TestPrepareDraftRefusesForeignFrom(t *testing.T) {
	a := sendingApp()
	build := func(from string) []byte {
		b, err := compose.Build(compose.Options{
			From: model.Address{Email: from}, To: []model.Address{{Email: "you@example.net"}},
			Bcc: []model.Address{{Email: "hidden@example.net"}}, Subject: "s", Text: "t", IncludeBcc: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return b.Raw
	}
	if _, err := a.prepareDraft(build("boss@example.com")); err == nil || !strings.Contains(err.Error(), "can't send from boss@example.com") {
		t.Errorf("err = %v", err)
	}
	out, err := a.prepareDraft(build("sales@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out.Recipients, []string{"you@example.net", "hidden@example.net"}) || strings.Contains(string(out.Raw), "hidden@") {
		t.Errorf("recipients %v, raw:\n%s", out.Recipients, out.Raw)
	}
}

// The result always carries every field, with empty lists rather than null.
func TestSentJSONShape(t *testing.T) {
	res := sentJSON{Sent: true, Recipients: sentRecipients{To: emails([]model.Address{{Email: "a@b.com"}}), Cc: emails(nil), Bcc: emails(nil)}}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"sent", "id", "message_id", "thread_id", "profile", "from", "recipients", "subject", "draft_id"} {
		if _, ok := m[k]; !ok {
			t.Errorf("result lacks %q: %s", k, raw)
		}
	}
	if want := `"recipients":{"to":["a@b.com"],"cc":[],"bcc":[]}`; !strings.Contains(string(raw), want) {
		t.Errorf("recipients = %s, want %s", raw, want)
	}
	if _, ok := m["warning"]; ok {
		t.Errorf("empty warning should be omitted: %s", raw)
	}
}
