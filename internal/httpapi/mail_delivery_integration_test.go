package httpapi

import (
	"bytes"
	"encoding/json"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/mail"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/mailer"
	"mcmods-cn-backend/internal/queue"
)

// Capture the actual SMTP DATA bytes after the HTTP handler or worker has
// checked authorization, chosen a language and loaded the saved settings.
func localMailSink(t *testing.T) (int, <-chan []byte) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	captured := make(chan []byte, 8)
	go func() {
		defer close(captured)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			peer := textproto.NewConn(conn)
			_ = peer.PrintfLine("220 local.test ESMTP")
			for {
				line, err := peer.ReadLine()
				if err != nil {
					break
				}
				if line == "QUIT" {
					_ = peer.PrintfLine("221 bye")
					break
				}
				if line == "DATA" {
					_ = peer.PrintfLine("354 continue")
					data, err := peer.ReadDotBytes()
					if err != nil {
						break
					}
					captured <- data
				}
				if err = peer.PrintfLine("250 ok"); err != nil {
					break
				}
			}
			_ = peer.Close()
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return listener.Addr().(*net.TCPAddr).Port, captured
}

func TestSystemMailDeliveryIntegration(t *testing.T) {
	f := newTEST024MailFixture(t)
	port, captured := localMailSink(t)
	payload, err := f.server.sealSystemSetting(mailConfigPayload{Enabled: true, Host: "127.0.0.1", Port: port, From: "sender@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(f.ctx, `insert into system_settings(key,value) values ('mail.smtp',$1::jsonb),('site.general','{"siteName":"Local & Co"}'::jsonb)`, payload); err != nil {
		t.Fatal(err)
	}
	var address string
	if err = f.db.QueryRow(f.ctx, `update users set preferred_ui_language='de-DE', email_verified=true where id=$1 returning email`, f.actorID).Scan(&address); err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(f.ctx, `insert into user_notification_settings(user_id,email_enabled) values($1,true) on conflict(user_id) do update set email_enabled=true`, f.actorID); err != nil {
		t.Fatal(err)
	}

	check := func(locale, subject, expected, operation string) {
		t.Helper()
		var data []byte
		select {
		case data = <-captured:
		case <-time.After(2 * time.Second):
			t.Fatal("no SMTP message")
		}
		msg, err := mail.ReadMessage(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		got, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
		if err != nil || got != "Local & Co · "+subject {
			t.Fatalf("subject %q %v", got, err)
		}
		if operation != "" && msg.Header.Get("X-MCMods-Delivery-ID") != mailer.DeliveryID(operation) {
			t.Error("missing event identifier")
		}
		media, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
		if err != nil || media != "multipart/alternative" {
			t.Fatal("missing alternatives", err)
		}
		parts := multipart.NewReader(msg.Body, params["boundary"])
		for _, kind := range []string{"text/plain", "text/html"} {
			p, err := parts.NextPart()
			if err != nil || !strings.HasPrefix(p.Header.Get("Content-Type"), kind) {
				t.Fatalf("missing %s part: %v", kind, err)
			}
			raw, err := io.ReadAll(p)
			if err != nil {
				t.Fatal(err)
			}
			body := string(raw)
			if kind == "text/html" {
				if !strings.Contains(body, `lang="`+locale+`"`) || !strings.Contains(body, "Local &amp; Co") {
					t.Fatalf("wrong HTML language or site for %s", locale)
				}
				body = html.UnescapeString(body)
			}
			for _, value := range []string{expected, mailFooter.forLocale(locale), "Local & Co"} {
				if !strings.Contains(body, value) {
					t.Errorf("%s missing content for %s", kind, locale)
				}
			}
		}
	}

	// The registered account has a German UI. Both anonymous responses must
	// still use the explicit request locale, including for an unknown address.
	for _, to := range []string{address, "unknown@example.test"} {
		f.require(t, "", http.MethodPost, "/api/v1/auth/email-code", emailCodeRequest{Email: to, Purpose: "login", Locale: "ja"}, 200)
		check("ja-JP", verificationSubjects["login"].jaJP, verificationSafety.jaJP, "")
	}
	f.require(t, "", http.MethodPost, "/api/v1/auth/password/forgot", emailCodeRequest{Email: address, Locale: "zh-HK"}, 200)
	check("zh-TW", verificationSubjects["reset"].zhTW, verificationSafety.zhTW, "")
	test := testMailRequest{To: "Test <test@example.test>", Locale: "es-MX"}
	f.require(t, f.denied, http.MethodPost, "/api/v1/admin/config/mail/test", test, http.StatusForbidden)
	f.require(t, f.token, http.MethodPost, "/api/v1/admin/config/mail/test", test, http.StatusOK)
	check("es-ES", testMailSubject.esES, "test@example.test", "")

	worker := NewNotificationWorker(f.db, nil, f.server.cache, f.cfg.SMTP, f.cfg.SettingsEncryptionKey)
	worker.FrontendOrigin = "https://front.example.test"
	event := notificationEvent{Action: "direct", RecipientID: f.actorID, Kind: "system", TemplateKey: "review_approved", TemplateValues: map[string]string{"name": "Example & Co"}, SendEmail: true, Data: map[string]any{"url": "/mods/42", "targetLabel": "Example & Co", "privateNote": "internal-only"}}
	if err = worker.createDirectNotification(queue.WithEventID(f.ctx, "mail-review"), event); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err = f.db.QueryRow(f.ctx, `select payload from nats_outbox where event_type='notification.email.requested' and aggregate_id=$1::bigint::text`, f.actorID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("internal-only")) {
		t.Fatal("internal data leaked to the mail event")
	}
	if _, err = f.db.Exec(f.ctx, `update users set preferred_ui_language='fr-FR' where id=$1`, f.actorID); err != nil {
		t.Fatal(err)
	}
	ctx := queue.WithEventID(f.ctx, "mail-review-delivery")
	for range 2 {
		if err = worker.handleEvent(ctx, raw); err != nil {
			t.Fatal(err)
		}
	}
	check("fr-FR", "Contenu approuvé", "https://front.example.test/mods/42", "mail-review-delivery")
	raw, err = json.Marshal(notificationEvent{Action: "email", RecipientID: f.actorID, Title: "Announcement", Body: "Original text"})
	if err != nil {
		t.Fatal(err)
	}
	if err = worker.handleEvent(queue.WithEventID(f.ctx, "mail-announcement"), raw); err != nil {
		t.Fatal(err)
	}
	check("fr-FR", "Notification système · Announcement", "Original text", "mail-announcement")
	if _, err = f.db.Exec(f.ctx, `update user_notification_settings set email_enabled=false where user_id=$1`, f.actorID); err != nil {
		t.Fatal(err)
	}
	if err = worker.handleEvent(queue.WithEventID(f.ctx, "mail-disabled"), raw); err != nil {
		t.Fatal(err)
	}
	if len(captured) != 0 {
		t.Fatal("duplicate or opted-out delivery")
	}
}
