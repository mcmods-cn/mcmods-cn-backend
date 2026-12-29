package mailer

import (
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"testing"
	"time"
)

func TestSendMessageSMTPAlternatives(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	port, result := newTEST024SMTP(t, test024SMTPBehavior{auth: true})
	message := Message{
		Subject:  "MCMods-cn · " + strings.Repeat("安全验证 ご確認 Тест ", 6),
		TextBody: ".first\n驗證碼 002319 = こんにちは\n\n" + strings.Repeat("é", 92) + " ",
		HTMLBody: "<p lang=\"zh-CN\">验证码 002319</p>\n<p>Тест</p>",
	}
	const event = "outbox:123\r\nX-Injected: yes"
	start := time.Now().Add(-time.Second)
	if err := New(test024SMTPConfig(port)).SendMessage(t.Context(), "Élodie <reader@example.test>", message, event); err != nil {
		t.Fatal(err)
	}
	report := receiveTEST024SMTP(t, result)
	if report.err != nil || !report.auth {
		t.Fatalf("delivery: %v auth=%t", report.err, report.auth)
	}
	raw, err := mail.ReadMessage(bytes.NewReader(report.message))
	if err != nil {
		t.Fatal(err)
	}
	headers := raw.Header
	for key, want := range map[string]string{
		"MIME-Version": "1.0", "Auto-Submitted": "auto-generated", "X-Injected": "",
		"Message-ID":           "<mcmods." + DeliveryID(event) + "@example.test>",
		"X-MCMods-Delivery-ID": DeliveryID(event),
	} {
		if got := headers.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	for key, want := range map[string]string{"From": "sender@example.test", "To": "reader@example.test"} {
		list, err := headers.AddressList(key)
		if err != nil || len(list) != 1 || list[0].Address != want {
			t.Fatalf("%s = %v, %v", key, list, err)
		}
	}
	date, err := time.Parse(time.RFC1123Z, headers.Get("Date"))
	if err != nil || date.Before(start) || date.After(time.Now()) {
		t.Fatalf("Date = %v err=%v", date, err)
	}
	subject := headers.Get("Subject")
	decoded, err := new(mime.WordDecoder).DecodeHeader(subject)
	if !strings.HasPrefix(strings.ToLower(subject), "=?utf-8?q?") || err != nil || decoded != message.Subject {
		t.Fatalf("bad Q subject %q -> %q, %v", subject, decoded, err)
	}
	kind, params, err := mime.ParseMediaType(headers.Get("Content-Type"))
	if err != nil || kind != "multipart/alternative" || params["boundary"] == "" {
		t.Fatalf("bad MIME type: %s %v %v", kind, params, err)
	}
	reader := multipart.NewReader(raw.Body, params["boundary"])
	for _, want := range []struct{ kind, body string }{{"text/plain", message.TextBody}, {"text/html", message.HTMLBody}} {
		part, err := reader.NextRawPart()
		if err != nil {
			t.Fatal(err)
		}
		kind, params, err := mime.ParseMediaType(part.Header.Get("Content-Type"))
		if err != nil || kind != want.kind || params["charset"] != "UTF-8" || part.Header.Get("Content-Transfer-Encoding") != "quoted-printable" {
			t.Fatalf("bad part headers: %v, %v", part.Header, err)
		}
		encoded, err := io.ReadAll(part)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range bytes.Split(encoded, []byte("\n")) {
			if len(line) > 76 || bytes.IndexFunc(line, func(r rune) bool { return r > 127 }) >= 0 {
				t.Fatalf("invalid quoted-printable line %q", line)
			}
		}
		decoded, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(encoded)))
		if err != nil || string(decoded) != want.body {
			t.Fatalf("%s decoded to %q, %v", want.kind, decoded, err)
		}
	}
	if _, err := reader.NextRawPart(); err != io.EOF {
		t.Fatalf("unexpected part or missing terminator: %v", err)
	}
}

func TestMessageWireASCIISubject(t *testing.T) {
	for _, subject := range []string{"Your sign-in code", "=?UTF-8?q?literal?=", strings.Repeat("a_? =\t", 100)} {
		got := (Message{Subject: subject, HTMLBody: "<p>Test</p>"}).encodedSubject()
		for _, word := range strings.Split(got, "\r\n ") {
			if len(word) > 75 || !strings.HasPrefix(word, "=?UTF-8?q?") {
				t.Fatalf("bad encoded word %q", word)
			}
		}
		decoded, err := new(mime.WordDecoder).DecodeHeader(got)
		if err != nil || decoded != subject {
			t.Errorf("subject %q decoded to %q: %v", subject, decoded, err)
		}
		if (Message{Subject: subject}).encodedSubject() != subject {
			t.Fatal("legacy ASCII subject changed")
		}
	}
}

func TestMessageWireLineEndingsAndNonEventIDs(t *testing.T) {
	from := &mail.Address{Address: "sender@example.test"}
	to := &mail.Address{Address: "reader@example.test"}
	var previous string
	for range 2 {
		raw, err := (Message{Subject: "Login · 测试", TextBody: "one\ntwo\r\nthree", HTMLBody: "<p>one</p>\n"}).encode(from, to, "", time.Now())
		if err != nil || strings.ContainsAny(strings.ReplaceAll(string(raw), "\r\n", ""), "\r\n") {
			t.Fatalf("non-CRLF wire message %q, %v", raw, err)
		}
		parsed, err := mail.ReadMessage(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		id := parsed.Header.Get("Message-ID")
		if id == previous || !strings.HasSuffix(id, "@example.test>") || parsed.Header.Get("X-MCMods-Delivery-ID") != "" {
			t.Fatalf("unexpected non-event headers %v", parsed.Header)
		}
		previous = id
	}
}

func TestSendMessageRejectsHeaderLineBreaksBeforeDial(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	for _, field := range []string{"sender", "recipient", "subject"} {
		for _, br := range []string{"\r", "\n", "\r\n"} {
			cfg := test024SMTPConfig(1)
			to, subject := "reader@example.test", "Hello"
			injected := br + "Bcc: other@example.test"
			switch field {
			case "sender":
				cfg.From += injected
			case "recipient":
				to += injected
			case "subject":
				subject += injected
			}
			err := New(cfg).SendMessage(t.Context(), to, Message{Subject: subject, TextBody: "txt", HTMLBody: "<p>html</p>"}, "123")
			if err == nil || !strings.Contains(err.Error(), field) || !strings.Contains(err.Error(), "line break") {
				t.Errorf("%s %q did not fail preflight: %v", field, br, err)
			}
		}
	}
}
