// Command app is an app an organization connected, as the tests of a container's connections reach it:
// it serves HTTPS and answers each request with the access token it came with.
//
//	app <address> <certificate file> <key file>
package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: app <address> <certificate file> <key file>")
		os.Exit(2)
	}
	srv := &http.Server{Addr: os.Args[1], ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "the app was given %q\n", r.Header.Get("Authorization"))
	})}
	fmt.Fprintln(os.Stderr, srv.ListenAndServeTLS(os.Args[2], os.Args[3]))
	os.Exit(1)
}
