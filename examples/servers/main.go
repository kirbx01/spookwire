package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprint(w, body)
}

func newHandler(version string) http.Handler {
	v2 := version == "v2"
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, `{"status":"ok"}`)
	})

	mux.HandleFunc("GET /users/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		switch {
		case v2 && id == "1":
			writeJSON(w, http.StatusOK, fmt.Sprintf("{\n  \"roles\": [\"member\"],\n  \"email\": \"user%s@example.com\",\n  \"name\": \"User %s\",\n  \"id\": %s\n}", id, id, id))
		case v2 && id == "2":
			writeJSON(w, http.StatusOK, fmt.Sprintf(`{"id":%s,"name":"User %s","display_name":"User %s","roles":["member"]}`, id, id, id))
		default:
			writeJSON(w, http.StatusOK, fmt.Sprintf(`{"id":%s,"name":"User %s","email":"user%s@example.com","roles":["member"]}`, id, id, id))
		}
	})

	mux.HandleFunc("GET /orders", func(w http.ResponseWriter, r *http.Request) {
		if v2 {
			writeJSON(w, http.StatusOK, `{"orders":[{"id":100,"total":19.9,"status":"open"},{"id":101,"total":5.5,"status":"open"}]}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"orders":[{"id":100,"total":19.90,"status":"open"},{"id":101,"total":5.00,"status":"open"}]}`)
	})

	mux.HandleFunc("POST /orders", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, `{"id":102}`)
	})

	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) {
		delay := 5 * time.Millisecond
		if v2 {
			delay = 150 * time.Millisecond
		}
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		writeJSON(w, http.StatusOK, `{"slow":true}`)
	})

	mux.HandleFunc("GET /stamp", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, fmt.Sprintf(`{"value":"ok","generated_at":%q}`, time.Now().Format(time.RFC3339Nano)))
	})

	mux.HandleFunc("GET /legacy", func(w http.ResponseWriter, r *http.Request) {
		if v2 {
			writeJSON(w, http.StatusNotFound, `{"legacy":true}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"legacy":true}`)
	})

	return mux
}

func main() {
	v1Addr := flag.String("v1", "127.0.0.1:9001", "listen address of the baseline API (v1)")
	v2Addr := flag.String("v2", "127.0.0.1:9002", "listen address of the candidate API (v2)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	servers := []*http.Server{
		{Addr: *v1Addr, Handler: newHandler("v1"), ReadHeaderTimeout: 5 * time.Second},
		{Addr: *v2Addr, Handler: newHandler("v2"), ReadHeaderTimeout: 5 * time.Second},
	}
	errc := make(chan error, len(servers))
	for _, srv := range servers {
		go func(s *http.Server) {
			errc <- s.ListenAndServe()
		}(srv)
	}
	fmt.Printf("v1 listening on http://%s\nv2 listening on http://%s\n", *v1Addr, *v2Addr)

	select {
	case <-ctx.Done():
	case err := <-errc:
		fmt.Fprintln(os.Stderr, "server error:", err)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, srv := range servers {
		srv.Shutdown(shutdownCtx)
	}
}
