package notify

import (
	"bufio"
	"errors"
	"io"
	"log"
	"net"
	"net/smtp"
	"strings"
	"testing"
)

// fakeServer 极简 SMTP 服务端；dataEnd 决定收完整封信后怎么回应
func fakeServer(conn net.Conn, dataEnd string, closeAtAuth bool) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := func(s string) { io.WriteString(conn, s+"\r\n") }
	w("220 fake")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			w("250-fake")
			w("250 AUTH PLAIN")
		case strings.HasPrefix(cmd, "AUTH"):
			if closeAtAuth {
				return
			}
			w("235 ok")
		case strings.HasPrefix(cmd, "MAIL"), strings.HasPrefix(cmd, "RCPT"):
			w("250 ok")
		case cmd == "DATA":
			w("354 go")
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
			}
			switch dataEnd {
			case "close":
				return
			case "reject":
				w("554 spam")
			default:
				w("250 queued")
			}
		case cmd == "QUIT":
			if dataEnd == "ok_close_on_quit" {
				return
			}
			w("221 bye")
			return
		}
	}
}

func deliverWith(t *testing.T, dataEnd string, closeAtAuth bool) error {
	t.Helper()
	cli, srv := net.Pipe()
	go fakeServer(srv, dataEnd, closeAtAuth)
	c, err := smtp.NewClient(cli, "localhost")
	if err != nil {
		t.Fatal(err)
	}
	m := &Mailer{cfg: SMTPConfig{Host: "localhost", From: "a@b.c", Password: "x"}, logger: log.New(io.Discard, "", 0)}
	return m.deliver(c, "to@b.c", m.message("to@b.c", "s", "body"))
}

func TestDeliverNoDuplicate(t *testing.T) {
	if err := deliverWith(t, "ok", false); err != nil {
		t.Fatalf("正常发送应成功: %v", err)
	}
	if err := deliverWith(t, "ok_close_on_quit", false); err != nil {
		t.Fatalf("服务器已收下、QUIT 时断开应算成功: %v", err)
	}
	err := deliverWith(t, "close", false)
	var ms errMaybeSent
	if !errors.As(err, &ms) {
		t.Fatalf("发完信后断开应判为可能已发出, got %v", err)
	}
	m := &Mailer{logger: log.New(io.Discard, "", 0)}
	if !m.maybeSent("to@b.c", err) {
		t.Fatal("maybeSent 应返回 true，不再重发")
	}
	err = deliverWith(t, "reject", false)
	if err == nil || errors.As(err, &ms) {
		t.Fatalf("服务器明确拒收应允许重试, got %v", err)
	}
	err = deliverWith(t, "ok", true)
	if err == nil || errors.As(err, &ms) {
		t.Fatalf("登录阶段断开应允许重试, got %v", err)
	}
}
