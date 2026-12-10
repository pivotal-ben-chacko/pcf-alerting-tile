package main

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"
)

// A minimal SMTP server that records the conversation.
func fakeSMTP(t *testing.T) (host string, port int, got chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got = make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var log strings.Builder
		r := bufio.NewReader(conn)
		say := func(s string) { conn.Write([]byte(s + "\r\n")) }
		say("220 fake ESMTP")
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				break
			}
			log.WriteString(line)
			cmd := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case inData:
				if cmd == "." {
					inData = false
					say("250 queued")
				}
			case strings.HasPrefix(cmd, "EHLO"):
				say("250 fake")
			case cmd == "DATA":
				inData = true
				say("354 go ahead")
			case cmd == "QUIT":
				say("221 bye")
				got <- log.String()
				return
			default:
				say("250 ok")
			}
		}
		got <- log.String()
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port, got
}

func TestSendMail(t *testing.T) {
	host, port, got := fakeSMTP(t)
	cfg := SMTPConfig{Host: host, Port: port, From: "PCF Alerts <alerts@example.com>", To: "a@example.com, b@example.com", TLSMode: "none"}
	msg := BuildMessage(cfg, "[ALERT] prod: VM is unresponsive", "line one\nline two\n", time.Now())
	if err := SendMail(cfg, msg); err != nil {
		t.Fatal(err)
	}
	conv := <-got
	for _, want := range []string{"MAIL FROM:<alerts@example.com>", "RCPT TO:<a@example.com>", "RCPT TO:<b@example.com>",
		"Subject: [ALERT] prod: VM is unresponsive", "To: a@example.com, b@example.com", "line one\r\nline two\r\n"} {
		if !strings.Contains(conv, want) {
			t.Errorf("SMTP conversation is missing %q:\n%s", want, conv)
		}
	}
}

func TestSendMailRequiresSTARTTLS(t *testing.T) {
	host, port, _ := fakeSMTP(t)
	cfg := SMTPConfig{Host: host, Port: port, From: "a@example.com", To: "b@example.com", TLSMode: "starttls"}
	err := SendMail(cfg, []byte("x"))
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("expected a STARTTLS error, got %v", err)
	}
}
