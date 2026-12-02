package compose

import (
	"bufio"
	"bytes"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/emersion/go-message/textproto"

	"gomail/internal/model"
)

// Outgoing is a saved message made ready for SMTP submission.
type Outgoing struct {
	Raw        []byte          // the message to submit, without a Bcc header
	From       model.Address   // first From address
	To, Cc     []model.Address // as written in the header
	Bcc        []model.Address // from the stripped Bcc header
	Recipients []string        // envelope recipients: To, Cc and Bcc, deduplicated
	MessageID  string          // without <>; generated when the draft had none
}

// PrepareForSend readies an existing raw message (e.g. a saved draft) for
// SMTP submission: it collects envelope recipients from To/Cc/Bcc, strips the
// Bcc header, gives it a new Date (never the draft's own) and adds a Message-ID if there isn't one. Only
// the header is rewritten; the body bytes are passed through untouched, and
// every other header (In-Reply-To and References included) is kept.
func PrepareForSend(raw []byte) (*Outgoing, error) {
	r := bytes.NewReader(raw)
	br := bufio.NewReader(r)
	h, err := textproto.ReadHeader(br)
	if err != nil {
		return nil, fmt.Errorf("compose: reading message header: %w", err)
	}
	body := raw[len(raw)-r.Len()-br.Buffered():]

	fromList, err := headerAddresses(h, "From")
	if err != nil {
		return nil, err
	}
	if len(fromList) == 0 {
		return nil, fmt.Errorf("compose: the message has no From address")
	}
	out := &Outgoing{From: fromList[0]}

	for _, l := range []struct {
		key string
		dst *[]model.Address
	}{{"To", &out.To}, {"Cc", &out.Cc}, {"Bcc", &out.Bcc}} {
		list, err := headerAddresses(h, l.key)
		if err != nil {
			return nil, err
		}
		*l.dst = list
		for _, a := range list {
			out.Recipients = append(out.Recipients, a.Email)
		}
	}
	out.Recipients = dedupeFold(out.Recipients)
	if len(out.Recipients) == 0 {
		return nil, fmt.Errorf("compose: the message has no recipients (To, Cc or Bcc)")
	}

	// Keep the message's own line endings (the header parser hands back
	// fields with CRLF).
	nl := []byte("\r\n")
	if i := bytes.IndexByte(raw, '\n'); i >= 0 && (i == 0 || raw[i-1] != '\r') {
		nl = []byte("\n")
	}
	line := func(b []byte) []byte {
		return bytes.ReplaceAll(b, []byte("\r\n"), nl)
	}

	for fs := h.FieldsByKey("Message-Id"); fs.Next(); {
		if id := cleanMsgID(fs.Value()); id != "" {
			out.MessageID = id
			break
		}
	}
	hadID := out.MessageID != ""

	// Gmail silently drops a submitted message that has the same Message-ID
	// and Date as one already in the mailbox (the draft it was made from):
	// nothing is filed in Sent. A draft saved and sent within the same second
	// would hit that, so the new Date is always made to differ.
	date := now()
	if old, err := mail.ParseDate(h.Get("Date")); err == nil && old.Unix() == date.Unix() {
		date = date.Add(time.Second)
	}

	var buf bytes.Buffer
	buf.Grow(len(raw) + 128)
	buf.Write(line(foldField("Date", date.Format(dateLayout))))
	if !hadID {
		if out.MessageID, err = generateMessageID(out.From.Email); err != nil {
			return nil, err
		}
		buf.Write(line(foldField("Message-ID", "<"+out.MessageID+">")))
	}
	for fs := h.Fields(); fs.Next(); {
		switch strings.ToLower(fs.Key()) {
		case "bcc", "date":
			continue
		case "message-id":
			if !hadID {
				continue // empty or malformed; replaced above
			}
		}
		rawField, err := fs.Raw()
		if err != nil {
			return nil, fmt.Errorf("compose: header %s: %w", fs.Key(), err)
		}
		buf.Write(line(rawField))
	}
	buf.Write(nl)
	buf.Write(body)
	out.Raw = buf.Bytes()
	return out, nil
}

// headerAddresses parses every occurrence of an address header, decoding
// RFC 2047 names. Values net/mail rejects get the tolerant command-line
// parser.
func headerAddresses(h textproto.Header, key string) ([]model.Address, error) {
	var out []model.Address
	for fs := h.FieldsByKey(key); fs.Next(); {
		v := strings.TrimSpace(fs.Value())
		if v == "" {
			continue
		}
		list, err := addressParser.ParseList(v)
		if err == nil {
			for _, a := range list {
				out = append(out, model.Address{Name: a.Name, Email: a.Address})
			}
			continue
		}
		if dec, derr := addressParser.WordDecoder.DecodeHeader(v); derr == nil {
			v = dec
		}
		loose, lerr := ParseAddressList(v)
		if lerr != nil {
			return nil, fmt.Errorf("compose: %s header: %w", key, lerr)
		}
		out = append(out, loose...)
	}
	return out, nil
}
