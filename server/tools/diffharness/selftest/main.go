// Command selftest is a stand-in for server B that proves the harness finds differences: it runs the Rust
// binary (DIFFH_SELFTEST_RUST, default target/debug/orbit) on a private port with the same arguments, and
// answers through a proxy that
//   - returns 404 route_not_found for paths that contain DIFFH_SELFTEST_UNPORT (default "/chat/"),
//   - removes "email" and sets "display_name" to null in JSON bodies of /api/v1/auth/me.
//
// Usage: diffharness replay --b-bin <built selftest> SCENARIO.json
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
)

func main() {
	args := append([]string{}, os.Args[1:]...)
	listen, inner := "", ""
	for i, arg := range args {
		if arg == "--listen" && i+1 < len(args) {
			port, err := freePort()
			if err != nil {
				fail(err)
			}
			listen, inner = args[i+1], "127.0.0.1:"+strconv.Itoa(port)
			args[i+1] = inner
		}
	}
	if listen == "" {
		// Not `serve`: behave as the real binary.
		os.Exit(runRust(args))
	}
	rust := exec.Command(rustBinary(), args...)
	rust.Stdout, rust.Stderr, rust.Env = os.Stdout, os.Stderr, os.Environ()
	if err := rust.Start(); err != nil {
		fail(err)
	}
	go func() {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
		<-signals
		_ = rust.Process.Signal(syscall.SIGTERM)
		_ = rust.Wait()
		os.Exit(0)
	}()
	unport := os.Getenv("DIFFH_SELFTEST_UNPORT")
	if unport == "" {
		unport = "/chat/"
	}
	target, _ := url.Parse("http://" + inner)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = mutate
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, unport) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"type":"https://docs.orbit.dev/problems/route_not_found","title":"Route not found","status":404,"code":"route_not_found","detail":"The requested route does not exist.","instance":%q}`, r.URL.Path)
			return
		}
		proxy.ServeHTTP(w, r)
	})
	fail(http.ListenAndServe(listen, handler))
}

func mutate(response *http.Response) error {
	if response.Request.URL.Path != "/api/v1/auth/me" || !strings.Contains(response.Header.Get("Content-Type"), "json") {
		return nil
	}
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) == nil {
		delete(body, "email")
		body["display_name"] = nil
		raw, _ = json.Marshal(body)
	}
	response.Body = io.NopCloser(bytes.NewReader(raw))
	response.ContentLength = int64(len(raw))
	response.Header.Set("Content-Length", strconv.Itoa(len(raw)))
	return nil
}

func rustBinary() string {
	if bin := os.Getenv("DIFFH_SELFTEST_RUST"); bin != "" {
		return bin
	}
	return "target/debug/orbit"
}

func runRust(args []string) int {
	cmd := exec.Command(rustBinary(), args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return exit.ExitCode()
		}
		fail(err)
	}
	return 0
}

func freePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "selftest:", err)
	os.Exit(1)
}
