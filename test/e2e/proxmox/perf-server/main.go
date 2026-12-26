// Command perf-server is a lightweight HTTP server used by the Proxmox
// performance tests. It serves /healthz and /bytes/<n> responses with a
// deterministic payload size so wrk can measure throughput and latency.
package main

import (
	"flag"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func main() {
	addr := flag.String("addr", ":8081", "listen address")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/bytes/", func(w http.ResponseWriter, r *http.Request) {
		sizeStr := strings.TrimPrefix(r.URL.Path, "/bytes/")
		size, err := strconv.Atoi(sizeStr)
		if err != nil || size < 0 || size > 16*1024*1024 {
			http.Error(w, "invalid size", http.StatusBadRequest)
			return
		}
		body := make([]byte, size)
		for i := range body {
			body[i] = 'a'
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(size))
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok\n"))
	})

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("perf-server listening on %s", *addr)
	log.Fatal(srv.ListenAndServe())
}
