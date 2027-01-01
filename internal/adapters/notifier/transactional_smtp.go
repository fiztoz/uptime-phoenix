package notifier

import (
	"context"
	"fmt"
	"html"
	"time"

	"gopkg.in/mail.v2"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// transactionalSMTPTimeout bounds one email, from the connection to the answer.
const transactionalSMTPTimeout = 30 * time.Second

// TransactionalSMTP delivers ad-hoc email using an SMTP notification config.
// It is intentionally separate from the registered SMTPSender alert adapter
// so alert formatting can evolve without affecting subscription mail.
type TransactionalSMTP struct{}

// NewTransactionalSMTP returns a ports.TransactionalEmailSender.
func NewTransactionalSMTP() *TransactionalSMTP {
	return &TransactionalSMTP{}
}

// Send delivers msg to msg.To using smtpConfig (host/port/username/password/from/use_tls).
// The config "to" field is ignored — the message recipient always wins.
func (TransactionalSMTP) Send(ctx context.Context, smtpConfig map[string]any, msg ports.EmailMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if msg.To == "" {
		return fmt.Errorf("transactional smtp: recipient is required")
	}
	if msg.Subject == "" {
		return fmt.Errorf("transactional smtp: subject is required")
	}

	host, _ := smtpConfig["host"].(string)
	if host == "" {
		return fmt.Errorf("transactional smtp: host is required")
	}
	from, _ := smtpConfig["from"].(string)
	if from == "" {
		return fmt.Errorf("transactional smtp: from is required")
	}

	port := 587
	if p, ok := smtpConfig["port"].(float64); ok {
		port = int(p)
	} else if p, ok := smtpConfig["port"].(int); ok {
		port = p
	} else if p, ok := smtpConfig["port"].(int64); ok {
		port = int(p)
	}

	username, _ := smtpConfig["username"].(string)
	password, _ := smtpConfig["password"].(string)

	textBody := msg.TextBody
	htmlBody := msg.HTMLBody
	if htmlBody == "" && textBody != "" {
		// Safe fallback: escape plain text into a minimal HTML body.
		htmlBody = "<pre>" + html.EscapeString(textBody) + "</pre>"
	}

	m := mail.NewMessage()
	m.SetHeader("From", from)
	m.SetHeader("To", msg.To)
	m.SetHeader("Subject", msg.Subject)
	if textBody != "" {
		m.SetBody("text/plain", textBody)
		if htmlBody != "" {
			m.AddAlternative("text/html", htmlBody)
		}
	} else if htmlBody != "" {
		m.SetBody("text/html", htmlBody)
	} else {
		return fmt.Errorf("transactional smtp: body is required")
	}

	d := mail.NewDialer(host, port, username, password)
	d.Timeout = 10 * time.Second
	switch smtpStartTLS(smtpConfig) {
	case startTLSRequired:
		d.StartTLSPolicy = mail.MandatoryStartTLS
	case startTLSIfOffered:
		d.StartTLSPolicy = mail.OpportunisticStartTLS
	case startTLSNever:
		d.StartTLSPolicy = mail.NoStartTLS
	}

	// The dialer ignores ctx and waits without limit for a server that accepts
	// the connection but never greets.
	ctx, cancel := context.WithTimeout(ctx, transactionalSMTPTimeout)
	defer cancel()
	sent := make(chan error, 1)
	go func() { sent <- d.DialAndSend(m) }()
	select {
	case err := <-sent:
		if err != nil {
			return fmt.Errorf("transactional smtp: sending email: %w", err)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("transactional smtp: sending email: %w", ctx.Err())
	}
}

var _ ports.TransactionalEmailSender = (*TransactionalSMTP)(nil)
