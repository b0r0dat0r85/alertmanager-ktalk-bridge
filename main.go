package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"text/template"
	"time"
)

type Config struct {
	Server ServerConfig `json:"server"`
	KTalk  KTalkConfig  `json:"ktalk"`
}

type ServerConfig struct {
	Listen             string `json:"listen"`
	Path               string `json:"path"`
	ReadTimeout        string `json:"read_timeout"`
	WriteTimeout       string `json:"write_timeout"`
	IdleTimeout        string `json:"idle_timeout"`
	ReadHeaderTimeout  string `json:"read_header_timeout"`
	InboundBearerToken string `json:"inbound_bearer_token"`
}

type KTalkConfig struct {
	WebhookURL      string            `json:"webhook_url"`
	Timeout         string            `json:"timeout"`
	Headers         map[string]string `json:"headers"`
	RoomID          string            `json:"room_id"`
	ThreadID        *string           `json:"thread_id"`
	Format          string            `json:"format"`
	Mentions        []string          `json:"mentions"`
	MessageTemplate string            `json:"message_template"`
}

type AlertmanagerWebhook struct {
	Version           string            `json:"version"`
	GroupKey          string            `json:"groupKey"`
	TruncatedAlerts   int               `json:"truncatedAlerts"`
	Status            string            `json:"status"`
	Receiver          string            `json:"receiver"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	ExternalURL       string            `json:"externalURL"`
	Alerts            []AMAlert         `json:"alerts"`
}

type AMAlert struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Fingerprint  string            `json:"fingerprint"`
}

type KTalkMessage struct {
	RoomID   string   `json:"room_id"`
	ThreadID *string  `json:"thread_id"`
	Format   string   `json:"format"`
	Message  string   `json:"message"`
	Mentions []string `json:"mentions"`
}

type App struct {
	cfg        Config
	tmpl       *template.Template
	httpClient *http.Client
}

func main() {
	configPath := flag.String("config", "config.json", "Path to JSON config file")
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	msgTmpl, err := buildTemplate(cfg.KTalk.MessageTemplate)
	if err != nil {
		log.Fatalf("parse message template: %v", err)
	}

	ktalkTimeout, err := parseDurationDefault(cfg.KTalk.Timeout, 10*time.Second)
	if err != nil {
		log.Fatalf("parse ktalk timeout: %v", err)
	}

	app := &App{
		cfg:  cfg,
		tmpl: msgTmpl,
		httpClient: &http.Client{
			Timeout: ktalkTimeout,
		},
	}

	mux := http.NewServeMux()
	path := cfg.Server.Path
	if path == "" {
		path = "/alertmanager"
	}

	mux.HandleFunc(path, app.handleAlertmanager)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	readTimeout, err := parseDurationDefault(cfg.Server.ReadTimeout, 10*time.Second)
	if err != nil {
		log.Fatalf("parse read timeout: %v", err)
	}
	writeTimeout, err := parseDurationDefault(cfg.Server.WriteTimeout, 15*time.Second)
	if err != nil {
		log.Fatalf("parse write timeout: %v", err)
	}
	idleTimeout, err := parseDurationDefault(cfg.Server.IdleTimeout, 60*time.Second)
	if err != nil {
		log.Fatalf("parse idle timeout: %v", err)
	}
	readHeaderTimeout, err := parseDurationDefault(cfg.Server.ReadHeaderTimeout, 5*time.Second)
	if err != nil {
		log.Fatalf("parse read_header_timeout: %v", err)
	}

	addr := cfg.Server.Listen
	if addr == "" {
		addr = ":8080"
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           loggingMiddleware(mux),
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		ReadHeaderTimeout: readHeaderTimeout,
	}

	go func() {
		log.Printf("starting server on %s, webhook path %s", addr, path)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listen: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	log.Println("shutting down")
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("shutdown error: %v", err)
	}
}

func (a *App) handleAlertmanager(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if token := strings.TrimSpace(a.cfg.Server.InboundBearerToken); token != "" {
		got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if got != token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	defer r.Body.Close()

	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	var payload AlertmanagerWebhook
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}

	msg, err := a.renderMessage(payload)
	if err != nil {
		http.Error(w, fmt.Sprintf("template render failed: %v", err), http.StatusInternalServerError)
		return
	}

	out := KTalkMessage{
		RoomID:   a.cfg.KTalk.RoomID,
		ThreadID: a.cfg.KTalk.ThreadID,
		Format:   a.cfg.KTalk.Format,
		Message:  msg,
		Mentions: a.cfg.KTalk.Mentions,
	}

	if strings.TrimSpace(out.RoomID) == "" {
		http.Error(w, "ktalk.room_id is empty", http.StatusInternalServerError)
		return
	}
	if strings.TrimSpace(out.Format) == "" {
		out.Format = "plain"
	}
	if strings.TrimSpace(out.Message) == "" {
		http.Error(w, "rendered message is empty", http.StatusInternalServerError)
		return
	}

	if err := a.sendToKTalk(r.Context(), out); err != nil {
		http.Error(w, fmt.Sprintf("failed to send to ktalk: %v", err), http.StatusBadGateway)
		return
	}

	log.Printf(
		"forwarded alertmanager notification: receiver=%q status=%q alerts=%d groupKey=%q",
		payload.Receiver,
		payload.Status,
		len(payload.Alerts),
		payload.GroupKey,
	)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"status":"forwarded"}`))
}

func (a *App) renderMessage(payload AlertmanagerWebhook) (string, error) {
	var buf bytes.Buffer
	if err := a.tmpl.Execute(&buf, payload); err != nil {
		return "", err
	}
	return strings.TrimSpace(buf.String()), nil
}

func (a *App) sendToKTalk(ctx context.Context, msg KTalkMessage) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.KTalk.WebhookURL, bytes.NewReader(b))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	for k, v := range a.cfg.KTalk.Headers {
		req.Header.Set(k, v)
	}

	log.Printf("ktalk debug request: method=%s url=%s headers=%v", req.Method, req.URL.String(), req.Header)
	log.Printf("ktalk debug payload: %s", string(b))
	log.Printf("ktalk debug curl: %s", buildCurlCommand(req, b))

	start := time.Now()
	resp, err := a.httpClient.Do(req)
	if err != nil {
		log.Printf("ktalk debug response error: %v", err)
		return err
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	respBodyStr := strings.TrimSpace(string(respBody))
	log.Printf(
		"ktalk debug response: status=%s code=%d took=%s body=%q",
		resp.Status,
		resp.StatusCode,
		time.Since(start).Round(time.Millisecond),
		respBodyStr,
	)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ktalk returned %s: %s", resp.Status, respBodyStr)
	}

	return nil
}

func buildCurlCommand(req *http.Request, body []byte) string {
	parts := []string{
		"curl",
		"-X", shellSingleQuote(req.Method),
		shellSingleQuote(req.URL.String()),
	}

	keys := make([]string, 0, len(req.Header))
	for k := range req.Header {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		for _, v := range req.Header[k] {
			parts = append(parts, "-H", shellSingleQuote(fmt.Sprintf("%s: %s", k, v)))
		}
	}

	parts = append(parts, "--data-raw", shellSingleQuote(string(body)))
	return strings.Join(parts, " ")
}

func shellSingleQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'"'"'`) + "'"
}

func loadConfig(path string) (Config, error) {
	var cfg Config

	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}

	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, err
	}

	if strings.TrimSpace(cfg.KTalk.WebhookURL) == "" {
		return cfg, errors.New("ktalk.webhook_url is required")
	}
	if strings.TrimSpace(cfg.KTalk.RoomID) == "" {
		return cfg, errors.New("ktalk.room_id is required")
	}
	if strings.TrimSpace(cfg.KTalk.MessageTemplate) == "" {
		return cfg, errors.New("ktalk.message_template is required")
	}

	return cfg, nil
}

func parseDurationDefault(raw string, def time.Duration) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	return time.ParseDuration(raw)
}

func buildTemplate(src string) (*template.Template, error) {
	funcs := template.FuncMap{
		"upper": strings.ToUpper,
		"lower": strings.ToLower,
		"join":  strings.Join,
		"default": func(def, val string) string {
			if strings.TrimSpace(val) == "" {
				return def
			}
			return val
		},
		"json": func(v any) string {
			b, _ := json.Marshal(v)
			return string(b)
		},
		"since": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return time.Since(t).Round(time.Second).String()
		},
	}

	return template.New("message").Funcs(funcs).Parse(src)
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s from=%s took=%s", r.Method, r.URL.Path, r.RemoteAddr, time.Since(start).Round(time.Millisecond))
	})
}
