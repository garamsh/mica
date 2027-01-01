// Command ask asks an http:// URL from inside a container and prints the status and the body, or why
// there was no answer. busybox speaks to no Unix socket, so the tests of a container's gateway socket
// put this program into it.
//
//	ask <url>            over the container's network
//	ask <url> <socket>   by the proxy on a Unix socket
package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func main() {
	answer, err := ask(os.Args[1:])
	if err != nil {
		fmt.Println("no answer:", err)
		os.Exit(1)
	}
	fmt.Println(answer)
}

func ask(args []string) (string, error) {
	if len(args) == 0 || len(args) > 2 {
		return "", fmt.Errorf("usage: ask <url> [<socket>]")
	}
	transport := &http.Transport{}
	if len(args) == 2 {
		transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "gateway"})
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", args[1])
		}
	}
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Get(args[0])
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d %s", resp.StatusCode, strings.TrimSpace(string(body))), nil
}
