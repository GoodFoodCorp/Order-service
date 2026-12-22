package mailer

import (
	"bufio"
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goodfood/order-service/internal/domain"
)

// fakeSMTP is a minimal plain-text SMTP server (no STARTTLS, no AUTH).
type fakeSMTP struct {
	ln       net.Listener
	mu       sync.Mutex
	from, to string
	data     string
	rejectTo bool
}

func newFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &fakeSMTP{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *fakeSMTP) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *fakeSMTP) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(line string) { _, _ = c.Write([]byte(line + "\r\n")) }
	say("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			say("250 fake")
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			s.mu.Lock()
			s.from = strings.TrimSpace(line[len("MAIL FROM:"):])
			s.mu.Unlock()
			say("250 ok")
		case strings.HasPrefix(cmd, "RCPT TO:"):
			if s.rejectTo {
				say("550 no such user")
				continue
			}
			s.mu.Lock()
			s.to = strings.TrimSpace(line[len("RCPT TO:"):])
			s.mu.Unlock()
			say("250 ok")
		case cmd == "DATA":
			say("354 go")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			s.mu.Lock()
			s.data = b.String()
			s.mu.Unlock()
			say("250 queued")
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func testInvoice() *domain.Invoice {
	return &domain.Invoice{Number: "GF-2026-000009", IssuedAt: time.Now(), OrderID: "order-123456789",
		CustomerEmail: "client@example.com", Seller: domain.Seller{Name: "Good Food"},
		Lines: []domain.InvoiceLine{{Label: "Burger", Quantity: 1, TotalCents: 1000, VATRate: 10}}, TotalCents: 1000}
}

func TestNewDefaultsToSubmissionPort(t *testing.T) {
	assert.Equal(t, 587, New(Config{Host: "h"}).cfg.Port)
	assert.Equal(t, 25, New(Config{Host: "h", Port: 25}).cfg.Port)
}

func TestSendInvoiceDeliversAMultipartMessage(t *testing.T) {
	srv := newFakeSMTP(t)
	m := New(Config{Host: "127.0.0.1", Port: srv.port(), From: "Good Food <no-reply@goodfood.test>",
		FrontendURL: "https://app.goodfood.test/"})

	require.NoError(t, m.SendInvoice(context.Background(), testInvoice()))

	srv.mu.Lock()
	defer srv.mu.Unlock()
	assert.Contains(t, srv.from, "no-reply@goodfood.test")
	assert.NotContains(t, srv.from, "Good Food", "the envelope holds the bare address")
	assert.Contains(t, srv.to, "client@example.com")
	assert.Contains(t, srv.data, "Subject: Votre facture Good Food GF-2026-000009")
	assert.Contains(t, srv.data, "multipart/alternative")
	assert.Contains(t, srv.data, "text/plain")
	assert.Contains(t, srv.data, "text/html")
	assert.Contains(t, srv.data, "https://app.goodfood.test/orders/order-123456789")
}

func TestSendRefusesHeaderInjectionInTheRecipient(t *testing.T) {
	m := New(Config{Host: "127.0.0.1", Port: 1})
	inv := testInvoice()
	inv.CustomerEmail = "a@b.c\r\nBcc: evil@x.y"
	err := m.SendInvoice(context.Background(), inv)
	require.EqualError(t, err, "invalid recipient")
}

func TestSendReportsRejectedRecipientAndUnreachableServer(t *testing.T) {
	srv := newFakeSMTP(t)
	srv.rejectTo = true
	m := New(Config{Host: "127.0.0.1", Port: srv.port(), From: "x@y.z"})
	require.ErrorContains(t, m.SendInvoice(context.Background(), testInvoice()), "no such user")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	err = New(Config{Host: "127.0.0.1", Port: port}).SendInvoice(context.Background(), testInvoice())
	require.ErrorContains(t, err, "smtp dial")
}

func TestAddressOf(t *testing.T) {
	assert.Equal(t, "no-reply@x.y", addressOf("Good Food <no-reply@x.y>"))
	assert.Equal(t, "plain@x.y", addressOf("plain@x.y"))
}

func TestRandomHexLengthAndUniqueness(t *testing.T) {
	a, b := randomHex(8), randomHex(8)
	assert.Len(t, a, 16)
	assert.NotEqual(t, a, b)
}
