package mailer

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
	"time"
)

// Message contains two representations of the same content. An empty HTMLBody
// preserves the single-part, unencoded text format used by Send and SendEvent.
type Message struct {
	Subject  string
	TextBody string
	HTMLBody string
}

func (msg Message) encodedSubject() string {
	encoded := mime.QEncoding.Encode("UTF-8", msg.Subject)
	if encoded != msg.Subject {
		// Fold only between complete encoded words.
		return strings.ReplaceAll(encoded, " ", "\r\n ")
	}
	if msg.HTMLBody == "" {
		return encoded
	}
	// Go leaves printable ASCII alone. Use Q words for these subjects too,
	// so that literal input resembling an encoded word stays literal.
	var out strings.Builder
	escape := strings.NewReplacer(" ", "_", "_", "=5F", "?", "=3F", "=", "=3D", "\t", "=09")
	for rest := msg.Subject; rest != ""; {
		if out.Len() > 0 {
			out.WriteString("\r\n ")
		}
		// A Q word can hold 63 payload bytes, at most 3 per ASCII byte.
		n := min(21, len(rest))
		out.WriteString("=?UTF-8?q?")
		out.WriteString(escape.Replace(rest[:n]))
		out.WriteString("?=")
		rest = rest[n:]
	}
	return out.String()
}

func (msg Message) encode(from, to *mail.Address, eventID string, now time.Time) ([]byte, error) {
	if strings.ContainsAny(msg.Subject, "\r\n") {
		return nil, errors.New("mail subject contains a line break")
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: %s\r\nTo: %s\r\nDate: %s\r\n", from, to, now.Format(time.RFC1123Z))
	fmt.Fprintf(&buf, "Subject: %s\r\nMIME-Version: 1.0\r\nAuto-Submitted: auto-generated\r\n", msg.encodedSubject())
	var id string
	if eventID != "" {
		id = DeliveryID(eventID)
		fmt.Fprintf(&buf, "X-MCMods-Delivery-ID: %s\r\n", id)
	} else {
		id = rand.Text()
	}
	domain := from.Address[strings.LastIndexByte(from.Address, '@')+1:]
	fmt.Fprintf(&buf, "Message-ID: <mcmods.%s@%s>\r\n", id, domain)
	const plain = `text/plain; charset="UTF-8"`
	if msg.HTMLBody == "" {
		buf.WriteString("Content-Type: " + plain + "\r\n\r\n")
		buf.WriteString(msg.TextBody)
		return buf.Bytes(), nil
	}
	parts := multipart.NewWriter(&buf)
	fmt.Fprintf(&buf, "Content-Type: multipart/alternative;\r\n boundary=%q\r\n\r\n", parts.Boundary())
	// RFC 2046 orders alternatives from least to most expressive.
	for _, part := range []struct{ mediaType, body string }{
		{plain, msg.TextBody}, {`text/html; charset="UTF-8"`, msg.HTMLBody},
	} {
		w, err := parts.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {part.mediaType},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, err
		}
		qp := quotedprintable.NewWriter(w)
		if _, err = io.WriteString(qp, part.body); err != nil {
			return nil, err
		}
		if err = qp.Close(); err != nil {
			return nil, err
		}
	}
	if err := parts.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
