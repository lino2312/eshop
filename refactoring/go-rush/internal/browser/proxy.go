package browser

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"eshop/go-rush/internal/accounts"
)

// StartLocalProxy 起一个 127.0.0.1 转发代理，自动给上游加 Proxy-Authorization，
// Chrome 连本地代理就不会弹认证框（与 Python start_local_proxy 同思路）。返回本地地址。
func StartLocalProxy(p *accounts.Proxy) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	authHeader := ""
	if p.User != "" {
		authHeader = "Basic " + base64.StdEncoding.EncodeToString([]byte(p.User+":"+p.Pass))
	}
	upstream := &url.URL{Scheme: "http", Host: p.Addr()}
	if p.User != "" {
		upstream.User = url.UserPassword(p.User, p.Pass)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(upstream), ResponseHeaderTimeout: 60 * time.Second}

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			tunnel(w, r, p.Addr(), authHeader)
			return
		}
		r.RequestURI = ""
		r.Header.Del("Proxy-Connection")
		resp, err := transport.RoundTrip(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), nil
}

func tunnel(w http.ResponseWriter, r *http.Request, upstreamAddr, authHeader string) {
	up, err := net.DialTimeout("tcp", upstreamAddr, 20*time.Second)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", r.Host, r.Host)
	if authHeader != "" {
		req += "Proxy-Authorization: " + authHeader + "\r\n"
	}
	req += "\r\n"
	_ = up.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := up.Write([]byte(req)); err != nil {
		up.Close()
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	br := bufio.NewReader(up)
	resp, err := http.ReadResponse(br, r)
	if err != nil || resp.StatusCode != http.StatusOK {
		up.Close()
		status := "no response"
		if resp != nil {
			status = resp.Status
		}
		http.Error(w, "upstream CONNECT failed: "+status, http.StatusBadGateway)
		return
	}
	_ = up.SetDeadline(time.Time{})

	hj, ok := w.(http.Hijacker)
	if !ok {
		up.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	client, cbuf, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))

	go func() {
		if n := cbuf.Reader.Buffered(); n > 0 {
			b, _ := cbuf.Reader.Peek(n)
			_, _ = up.Write(b)
		}
		_, _ = io.Copy(up, client)
		closeWrite(up)
	}()
	if n := br.Buffered(); n > 0 {
		b, _ := br.Peek(n)
		_, _ = client.Write(b)
	}
	_, _ = io.Copy(client, up)
	client.Close()
	up.Close()
}

func closeWrite(c net.Conn) {
	if tc, ok := c.(interface{ CloseWrite() error }); ok {
		_ = tc.CloseWrite()
	}
}
