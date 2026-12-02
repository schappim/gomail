package compose

import (
	"bytes"
	"github.com/emersion/go-message"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gomail/internal/model"
)

func TestParseAddressList(t *testing.T) {
	cases := []struct {
		in   string
		want []model.Address
	}{
		{"a@b.com", []model.Address{{Email: "a@b.com"}}},
		{"  Name <a@b.com>  ", []model.Address{{Name: "Name", Email: "a@b.com"}}},
		{`"Last, First" <a@b.com>, c@d.com`, []model.Address{{Name: "Last, First", Email: "a@b.com"}, {Email: "c@d.com"}}},
		{"a@b.com; c@d.com,,  ; ", []model.Address{{Email: "a@b.com"}, {Email: "c@d.com"}}},
		{"a@b.com\nc@d.com", []model.Address{{Email: "a@b.com"}, {Email: "c@d.com"}}},
		{"John Q. Public <john@x.com>", []model.Address{{Name: "John Q. Public", Email: "john@x.com"}}},
		{"bob@x.com <bob@x.com>", []model.Address{{Name: "bob@x.com", Email: "bob@x.com"}}},
		{"José Müller <jose@x.com>", []model.Address{{Name: "José Müller", Email: "jose@x.com"}}},
		{"=?utf-8?q?Jos=C3=A9?= <jose@x.com>", []model.Address{{Name: "José", Email: "jose@x.com"}}},
		{`"Smith; Jane" <jane@x.com>; <bare@x.com>`, []model.Address{{Name: "Smith; Jane", Email: "jane@x.com"}, {Email: "bare@x.com"}}},
		{`O'Brien, Pat (work, home) <pat@x.com>`, nil}, // unquoted comma splits the name off
		{"", nil},
		{" , ; ", nil},
	}
	for _, c := range cases {
		got, err := ParseAddressList(c.in)
		if c.want == nil && strings.Contains(c.in, "@") {
			if err == nil {
				t.Errorf("ParseAddressList(%q) = %v, want an error", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseAddressList(%q): %v", c.in, err)
			continue
		}
		if len(got) != len(c.want) {
			t.Errorf("ParseAddressList(%q) = %v, want %v", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("ParseAddressList(%q)[%d] = %+v, want %+v", c.in, i, got[i], c.want[i])
			}
		}
	}

	for _, bad := range []string{"not-an-email", "a@b.com, nope", "Name <>", "a@b.com>"} {
		_, err := ParseAddressList(bad)
		if err == nil {
			t.Errorf("ParseAddressList(%q) should fail", bad)
			continue
		}
		if bad == "a@b.com, nope" && !strings.Contains(err.Error(), `"nope"`) {
			t.Errorf("error should name the offending entry: %v", err)
		}
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	pdf := filepath.Join(dir, "Report Q3.PDF")
	os.WriteFile(pdf, []byte("%PDF-1.7"), 0o600)
	f, err := LoadFile(pdf)
	if err != nil {
		t.Fatal(err)
	}
	if f.Filename != "Report Q3.PDF" || f.ContentType != "application/pdf" || string(f.Data) != "%PDF-1.7" {
		t.Errorf("LoadFile = %+v", f)
	}

	unknown := filepath.Join(dir, "data.zzzunknown")
	os.WriteFile(unknown, []byte("plain words"), 0o600)
	if f, err := LoadFile(unknown); err != nil || !strings.HasPrefix(f.ContentType, "text/plain") {
		t.Errorf("sniffed type = %q (%v)", f.ContentType, err)
	}
	png := filepath.Join(dir, "noext")
	os.WriteFile(png, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), 0o600)
	if f, err := LoadFile(png); err != nil || f.ContentType != "image/png" {
		t.Errorf("sniffed PNG = %q (%v)", f.ContentType, err)
	}

	if _, err := LoadFile(filepath.Join(dir, "missing.txt")); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("missing file: %v", err)
	}
	if _, err := LoadFile(dir); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("directory: %v", err)
	}
}

func TestPrepareForSend(t *testing.T) {
	fixed := time.Date(2026, 10, 2, 13, 0, 0, 0, time.UTC)
	defer func(f func() time.Time) { now = f }(now)
	now = func() time.Time { return fixed }

	draft := mustBuild(t, Options{
		From: alice, To: []model.Address{bob}, Cc: []model.Address{carol, {Email: "BOB@example.com"}},
		Bcc: []model.Address{dave}, Subject: "draft", Text: "body text\n.\nwith a dot line",
		Attachments: []File{{Filename: "a.bin", Data: []byte{0, 1, 2}}},
		Date:        sendDate, IncludeBcc: true,
	})
	og, err := PrepareForSend(draft.Raw)
	if err != nil {
		t.Fatal(err)
	}
	out, from, rcpts := og.Raw, og.From.Email, og.Recipients
	if og.MessageID != draft.MessageID || len(og.To) != 1 || len(og.Cc) != 2 || len(og.Bcc) != 1 || og.Bcc[0].Email != dave.Email {
		t.Errorf("outgoing = id %q to %v cc %v bcc %v", og.MessageID, og.To, og.Cc, og.Bcc)
	}
	if from != "alice@example.com" {
		t.Errorf("from = %q", from)
	}
	if got := strings.Join(rcpts, ","); got != "bob@example.com,carol@example.com,dave@example.org" {
		t.Errorf("rcpts = %q", got)
	}
	if bytes.Contains(out, []byte("Bcc:")) || bytes.Contains(out, []byte("dave@")) {
		t.Errorf("Bcc not stripped:\n%s", out)
	}
	sep := []byte("\r\n\r\n")
	if !bytes.Equal(out[bytes.Index(out, sep):], draft.Raw[bytes.Index(draft.Raw, sep):]) {
		t.Errorf("body changed")
	}
	_, h := parse(t, out)
	if d, _ := h.Date(); !d.Equal(fixed) {
		t.Errorf("Date = %v, want %v", d, fixed)
	}
	if len(h.Values("Date")) != 1 {
		t.Errorf("Date fields = %v", h.Values("Date"))
	}
	if id, _ := h.MessageID(); id != draft.MessageID {
		t.Errorf("Message-ID = %q, want %q", id, draft.MessageID)
	}
	if s, _ := h.Subject(); s != "draft" {
		t.Errorf("Subject = %q", s)
	}

	// LF line endings, no Message-ID, encoded names, a group and two To fields.
	raw := "From: =?utf-8?q?Jos=C3=A9?= <jose@example.com>\n" +
		"To: undisclosed-recipients:;\n" +
		"To: x@example.com\n" +
		"Bcc: Hidden <hidden@example.com>,\n y@example.com\n" +
		"Date: Mon, 1 Jan 2024 00:00:00 +0000\n" +
		"Subject: hi\n\nline one\nline two\n"
	og, err = PrepareForSend([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	out, from, rcpts = og.Raw, og.From.Email, og.Recipients
	if og.From.Name != "José" || og.MessageID == "" || !strings.Contains(string(out), "Message-ID: <"+og.MessageID+">\n") {
		t.Errorf("from %+v, Message-ID %q", og.From, og.MessageID)
	}
	if from != "jose@example.com" || strings.Join(rcpts, ",") != "x@example.com,hidden@example.com,y@example.com" {
		t.Errorf("from = %q rcpts = %v", from, rcpts)
	}
	s := string(out)
	if strings.Contains(s, "\r\n") {
		t.Errorf("line endings changed:\n%q", s)
	}
	if !strings.HasSuffix(s, "\n\nline one\nline two\n") || strings.Contains(s, "hidden") || strings.Contains(s, "2024") {
		t.Errorf("output:\n%s", s)
	}
	if !strings.Contains(s, "Message-ID: <") || !strings.Contains(s, "@example.com>\n") {
		t.Errorf("Message-ID not added:\n%s", s)
	}

	for _, bad := range []string{
		"To: a@b.com\n\nbody",
		"From: a@b.com\nSubject: x\n\nbody",
	} {
		if _, err := PrepareForSend([]byte(bad)); err == nil {
			t.Errorf("PrepareForSend(%q) should fail", bad)
		}
	}
}

// A reply draft with a signature, an attachment and a Bcc must go out as it
// was saved: same thread, same body (signature once), same attachment bytes,
// and no Bcc header, though the Bcc recipient is still in the envelope.
func TestPrepareForSendKeepsReplyDraftIntact(t *testing.T) {
	fixed := time.Date(2026, 10, 2, 13, 0, 0, 0, time.UTC)
	defer func(f func() time.Time) { now = f }(now)
	now = func() time.Time { return fixed }

	payload := bytes.Repeat([]byte{0x00, 0xff, '\r', '\n', '.', 0x80}, 2000)
	o := Reply(origMessage(), []string{alice.Email}, false)
	o.From = alice
	o.Bcc = []model.Address{dave}
	o.Markdown = "Sounds **good**."
	o.Signature = &Signature{Text: "-- \nAlice Example\nUNIQUE-SIG-LINE", HTML: "<b>Alice</b> UNIQUE-SIG-LINE"}
	o.Attachments = []File{{Filename: "quote.pdf", ContentType: "application/pdf", Data: payload}}
	o.IncludeBcc = true
	draft := mustBuild(t, o)
	if !bytes.Contains(draft.Raw, []byte("Bcc: <dave@example.org>")) {
		t.Fatalf("the draft should carry its Bcc header:\n%.600s", draft.Raw)
	}

	og, err := PrepareForSend(draft.Raw)
	if err != nil {
		t.Fatal(err)
	}
	checkLines(t, og.Raw)
	root, h := parse(t, og.Raw)

	// Threading.
	if got := h.Get("In-Reply-To"); got != "<orig-2@example.com>" {
		t.Errorf("In-Reply-To = %q", got)
	}
	if got := h.Get("References"); got != "<orig-0@example.com> <orig-1@example.com> <orig-2@example.com>" {
		t.Errorf("References = %q", got)
	}
	if id, _ := h.MessageID(); id != draft.MessageID || og.MessageID != draft.MessageID {
		t.Errorf("Message-ID = %q / %q, want %q", id, og.MessageID, draft.MessageID)
	}
	if s, _ := h.Subject(); s != "Re: Lunch plans" {
		t.Errorf("Subject = %q", s)
	}

	// Bcc: delivered to, but not disclosed.
	if h.Has("Bcc") || bytes.Contains(og.Raw, []byte("dave@example.org")) {
		t.Errorf("Bcc leaked into the outgoing message")
	}
	if got := strings.Join(og.Recipients, ","); got != "bob@example.com,dave@example.org" {
		t.Errorf("envelope recipients = %q", got)
	}
	if len(og.To) != 1 || og.To[0].Email != bob.Email || len(og.Cc) != 0 || len(og.Bcc) != 1 || og.Bcc[0].Email != dave.Email {
		t.Errorf("to %v cc %v bcc %v", og.To, og.Cc, og.Bcc)
	}
	if og.From != alice {
		t.Errorf("From = %+v", og.From)
	}

	// Signature: once per body part, exactly as the draft had it.
	for _, mt := range []string{"text/plain", "text/html"} {
		part := root.find(mt)
		if part == nil {
			t.Fatalf("no %s part", mt)
		}
		if n := strings.Count(part.body, "UNIQUE-SIG-LINE"); n != 1 {
			t.Errorf("%s has the signature %d times, want 1", mt, n)
		}
	}
	draftRoot, _ := parse(t, draft.Raw)
	if root.find("text/plain").body != draftRoot.find("text/plain").body || root.find("text/html").body != draftRoot.find("text/html").body {
		t.Errorf("body changed between draft and send")
	}

	// Attachment: byte for byte.
	att := root.find("application/pdf")
	if att == nil {
		t.Fatalf("attachment missing; structure %s", root.structure())
	}
	if _, params, _ := att.header.ContentDisposition(); params["filename"] != "quote.pdf" {
		t.Errorf("attachment filename = %q", params["filename"])
	}
	e, err := message.Read(bytes.NewReader(og.Raw))
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	e.Walk(func(path []int, p *message.Entity, err error) error {
		if mt, _, _ := p.Header.ContentType(); mt == "application/pdf" {
			got, _ = io.ReadAll(p.Body)
		}
		return nil
	})
	if !bytes.Equal(got, payload) {
		t.Errorf("attachment bytes changed: got %d bytes, want %d", len(got), len(payload))
	}

	// The draft was built in the same second it is sent. Gmail drops a
	// submitted message whose Message-ID and Date match one in the mailbox, so
	// the outgoing Date must differ from the draft's.
	_, dh := parse(t, draft.Raw)
	draftDate, _ := dh.Date()
	sentDate, _ := h.Date()
	if !draftDate.Equal(fixed) || !sentDate.Equal(fixed.Add(time.Second)) {
		t.Errorf("draft Date %v, sent Date %v: want %v and one second later", draftDate, sentDate, fixed)
	}
}
