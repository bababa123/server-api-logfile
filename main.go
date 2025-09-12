package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type DailyLogger struct {
	dir           string
	retentionDays int
	mu            sync.Mutex
	currentDate   string
	file          *os.File
	stdlog        *log.Logger
	prefix        string
}

const formatDate string = "2006-01-02"

func NewDailyLogger(dir string, retentionDays int, prefix string) (*DailyLogger, error) {
	if retentionDays < 1 {
		return nil, errors.New("retentionDays must be >= 1")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	l := &DailyLogger{
		dir:           dir,
		retentionDays: retentionDays,
		prefix:        prefix,
		stdlog:        log.New(os.Stdout, "", 0), // used only for internal stderr/stdout diagnostics
	}
	if err := l.rotateIfNeededLocked(time.Now()); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *DailyLogger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		return l.file.Close()
	}
	return nil
}

func (l *DailyLogger) filenameFor(t time.Time) string {
	date := t.Format(formatDate)
	name := fmt.Sprintf("%s-%s.log", l.prefix, date)
	return filepath.Join(l.dir, name)
}

func (l *DailyLogger) rotateIfNeededLocked(now time.Time) error {
	today := now.Format(formatDate)
	if today == l.currentDate && l.file != nil {
		return nil
	}
	// close old
	if l.file != nil {
		_ = l.file.Close()
	}
	// open new
	fn := l.filenameFor(now)
	f, err := os.OpenFile(fn, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	l.file = f
	l.currentDate = today
	return l.cleanupOldLocked(now)
}

func (l *DailyLogger) cleanupOldLocked(now time.Time) error {
	cutoff := now.AddDate(0, 0, -l.retentionDays)
	pattern := filepath.Join(l.dir, l.prefix+"-*.log")
	files, err := filepath.Glob(pattern)
	if err != nil {
		return err
	}
	for _, p := range files {
		base := filepath.Base(p) // prefix-YYYY-MM-DD.log
		parts := strings.Split(base, "-")
		// expects at least [prefix, YYYY, MM, DD.log]
		if len(parts) < 4 {
			continue
		}
		dateStr := strings.Join(parts[len(parts)-3:], "-") // "YYYY-MM-DD.log"
		dateStr = strings.TrimSuffix(dateStr, ".log")
		t, err := time.Parse("2006-01-02", dateStr)
		if err != nil {
			continue
		}
		if t.Before(cutoff) {
			_ = os.Remove(p)
		}
	}
	return nil
}

func (l *DailyLogger) Write(level, msg string, fields map[string]string) error {
	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	if err := l.rotateIfNeededLocked(now); err != nil {
		return err
	}

	level = normalizeLevel(level)
	// build k=v
	var kvs []string
	for k, v := range fields {
		if k == "" || v == "" {
			continue
		}
		// sanitize spaces/newlines
		k = strings.ReplaceAll(k, " ", "_")
		v = strings.ReplaceAll(v, "\n", " ")
		v = strings.TrimSpace(v)
		kvs = append(kvs, fmt.Sprintf("%s=%q", k, v))
	}
	line := fmt.Sprintf("%s %-5s %s", now.UTC().Format(time.RFC3339), level, msg)
	if len(kvs) > 0 {
		line = line + " " + strings.Join(kvs, " ")
	}
	_, err := l.file.WriteString(line + "\n")
	return err
}

func normalizeLevel(lv string) string {
	switch strings.ToUpper(strings.TrimSpace(lv)) {
	case "DEBUG":
		return "DEBUG"
	case "WARN", "WARNING":
		return "WARN"
	case "ERROR", "ERR":
		return "ERROR"
	default:
		return "INFO"
	}
}

// ---------- HTTP API ----------

type logRequest struct {
	URL       string         `json:"url"`
	TimeStamp string         `json:"timestamp"`
	Level     string         `json:"level"`
	Message   string         `json:"message"`
	Meta      map[string]any `json:"meta"`
	UserAgent string         `json:"userAgent"`
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func makeServer(logger *DailyLogger, addr string) *http.Server {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	mux.HandleFunc("POST /log", func(w http.ResponseWriter, r *http.Request) {
		// cap body to 1MB
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		defer r.Body.Close()

		var req logRequest
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.Message) == "" {
			http.Error(w, "message is required", http.StatusBadRequest)
			return
		}
		if req.Meta == nil {
			req.Meta = map[string]any{}
		}
		meta := make(map[string]string)
		for k, v := range req.Meta {
			meta[k] = fmt.Sprint(v)
		}
		if err := logger.Write(req.Level, req.Message, meta); err != nil {
			http.Error(w, "write failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("accepted"))
	})

	s := &http.Server{
		Addr:              addr,
		Handler:           withCORS(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

func main() {
	// Config via env for convenience
	logDir := getenv("LOG_DIR", "./logs")
	retention := atoiDefault(getenv("LOG_RETENTION_DAYS", "7"), 7)
	prefix := getenv("LOG_PREFIX", "app")
	addr := getenv("HTTP_ADDR", ":8080")

	dl, err := NewDailyLogger(logDir, retention, prefix)
	if err != nil {
		log.Fatalf("logger init: %v", err)
	}
	defer dl.Close()

	// Background daily tick to ensure rotation soon after midnight
	go func() {
		ticker := time.NewTicker(1 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			// _ = dl.Write("DEBUG", "tick", map[string]string{"component": "rotator"})
		}
	}()

	srv := makeServer(dl, addr)

	// graceful shutdown
	go func() {
		log.Printf("HTTP listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server error: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	_ = dl.Close()
	log.Println("shutdown complete")
}

func atoiDefault(s string, def int) int {
	i, err := strconvAtoi(s)
	if err != nil {
		return def
	}
	return i
}

// tiny atoi to avoid pulling strconv? we still need strconv; include minimal wrapper.
func strconvAtoi(s string) (int, error) {
	// delegate to stdlib
	return strconv.Atoi(s)
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
