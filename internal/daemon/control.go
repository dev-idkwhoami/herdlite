package daemon

import (
	"context"
	"errors"
	"net/http"
	"time"

	"herdlite/internal/debugui"
	"herdlite/internal/mail"
)

// The daemon owns the control HTTP listener; SMTP is a separate service.
func (s Service) runLocalServices(ctx context.Context, smtp mail.Service) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	s.registerHTTPHandlers(mux)
	smtp.RegisterHTTP(mux)
	server := &http.Server{Addr: debugui.HTTPAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	results := make(chan error, 2)
	go func() { results <- smtp.Run(ctx) }()
	go func() {
		err := server.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		results <- err
	}()
	var first error
	remaining := 2
	select {
	case <-ctx.Done():
	case first = <-results:
		remaining--
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	if err := server.Shutdown(shutdown); err != nil {
		_ = server.Close()
	}
	for i := 0; i < remaining; i++ {
		first = errors.Join(first, <-results)
	}
	return first
}
