package hub

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStartAckDoesNotLeakPassword(t *testing.T) {
	const secret = "secret-pass"
	got := make(chan StartRequest, 1)
	s := &Server{
		Logger: log.New(io.Discard, "", 0),
		OnStart: func(req StartRequest) (string, error) {
			got <- req
			return "已开启 1 个账号，目标 iphone_18_pro 黑色 512GB", nil
		},
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	c := Dial(ctx, wsURL, "本机客户端", RolePayer, log.New(io.Discard, "", 0))
	if err := c.WaitConnected(ctx, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if !c.Send(Msg{
		Type:   TypeStart,
		Target: &TargetSpec{Product: "7", Color: "1", Storage: "2"},
		Accounts: []AccountCred{{
			Email: "a@b.c", Password: secret,
			Product: "2", Color: "1", Storage: "1", Check10: 13,
		}},
	}) {
		t.Fatal("send failed")
	}
	select {
	case m := <-c.Ack:
		if !m.OK {
			t.Fatalf("ack not ok: %s", m.Detail)
		}
		if strings.Contains(m.Detail, secret) {
			t.Fatal("ack contained password")
		}
	case <-ctx.Done():
		t.Fatal("no ack")
	}
	select {
	case req := <-got:
		if len(req.Accounts) != 1 || req.Accounts[0].Password != secret {
			t.Fatal("server did not receive the password")
		}
		if req.Accounts[0].Product != "2" || req.Accounts[0].Storage != "1" {
			t.Fatalf("per-account target not received: %+v", req.Accounts[0])
		}
	default:
		t.Fatal("OnStart was not called")
	}
	b, _ := json.Marshal(s.snapshot())
	if strings.Contains(string(b), secret) {
		t.Fatal("status page contained password")
	}
}
