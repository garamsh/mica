// Command ask asks a URL from inside a container and prints the status and the body, or why there was
// no answer. busybox speaks to no Unix socket, so the tests of a container's gateway socket put this
// program into it.
//
//	ask [flags] <url>            over the container's network
//	ask [flags] <url> <socket>   by the proxy on a Unix socket
//
//	-header "<name>: <value>"    sends the header; given once for each
//	-ca <file>                   trusts the roots of the PEM file alone
//	-post <body>                 posts the JSON body
//	-direct                      takes the socket for the server itself and not for a proxy
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// question is what ask is asked for.
type question struct {
	url, socket, ca, post string
	direct                bool
	headers               http.Header
}

func main() {
	q := question{headers: http.Header{}}
	flag.Func("header", "a header to send", func(line string) error {
		name, value, ok := strings.Cut(line, ": ")
		if !ok {
			return errors.New("not <name>: <value>")
		}
		q.headers.Add(name, value)
		return nil
	})
	flag.StringVar(&q.ca, "ca", "", "the PEM file of the roots to trust")
	flag.StringVar(&q.post, "post", "", "the JSON body to post")
	flag.BoolVar(&q.direct, "direct", false, "the socket is the server's")
	flag.Parse()
	if flag.NArg() == 0 || flag.NArg() > 2 {
		fmt.Println("usage: ask [flags] <url> [<socket>]")
		os.Exit(2)
	}
	q.url, q.socket = flag.Arg(0), flag.Arg(1)
	answer, err := ask(q)
	if err != nil {
		fmt.Println("no answer:", err)
		os.Exit(1)
	}
	fmt.Println(answer)
}

func ask(q question) (string, error) {
	transport := &http.Transport{}
	if q.socket != "" {
		if !q.direct {
			transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "gateway"})
		}
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", q.socket)
		}
	}
	if q.ca != "" {
		pem, err := os.ReadFile(q.ca)
		if err != nil {
			return "", err
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return "", fmt.Errorf("%s holds no certificate", q.ca)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	}
	method, body := http.MethodGet, io.Reader(nil)
	if q.post != "" {
		method, body = http.MethodPost, strings.NewReader(q.post)
		q.headers.Set("Content-Type", "application/json")
	}
	req, err := http.NewRequest(method, q.url, body)
	if err != nil {
		return "", err
	}
	req.Header = q.headers
	// The host a request names may be another than the one it goes to.
	if host := q.headers.Get("Host"); host != "" {
		req.Host = host
	}
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d %s", resp.StatusCode, strings.TrimSpace(string(answer))), nil
}
