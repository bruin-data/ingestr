package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/bruin-data/ingestr/pkg/webui"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/gorilla/websocket"
)

type Server struct {
	host     string
	port     int
	creds    *CredentialsManager
	jobs     *JobManager
	repo     RunRepository
	router   *chi.Mux
	upgrader websocket.Upgrader
}

// DefaultHost is the interface the server binds to unless told otherwise. The
// server has no authentication, so it must not be reachable from the network
// by default.
const DefaultHost = "127.0.0.1"

func New(port int, credsFile string, logsDir string, dbPath string) (*Server, error) {
	return NewWithBinary(port, credsFile, logsDir, dbPath, "")
}

func NewWithBinary(port int, credsFile string, logsDir string, dbPath string, binaryPath string) (*Server, error) {
	return NewWithHost(DefaultHost, port, credsFile, logsDir, dbPath, binaryPath)
}

func NewWithHost(host string, port int, credsFile string, logsDir string, dbPath string, binaryPath string) (*Server, error) {
	if host == "" {
		host = DefaultHost
	}
	repo, err := NewSQLiteRepository(dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create repository: %w", err)
	}

	s := &Server{
		host:  host,
		port:  port,
		creds: NewCredentialsManager(credsFile),
		jobs:  NewJobManager(logsDir, repo, binaryPath),
		repo:  repo,
		// The default CheckOrigin only accepts same-origin upgrades (or requests
		// without an Origin header), which is what the embedded UI needs.
		upgrader: websocket.Upgrader{},
	}
	s.setupRoutes()
	return s, nil
}

func (s *Server) setupRoutes() {
	s.router = chi.NewRouter()
	s.router.Use(middleware.Logger)
	s.router.Use(middleware.Recoverer)
	s.router.Use(s.hostGuard)
	s.router.Use(crossSiteGuard)

	s.router.Route("/api", func(r chi.Router) {
		r.Get("/connectors", s.handleGetConnectors)
		r.Get("/credentials", s.handleGetCredentials)
		r.Post("/credentials", s.handleSaveCredential)
		r.Delete("/credentials/{id}", s.handleDeleteCredential)
		r.Post("/run", s.handleRunJob)
		r.Get("/jobs/{id}", s.handleGetJob)
		r.Post("/jobs/{id}/cancel", s.handleCancelJob)
		r.Get("/runs", s.handleListRuns)
		r.Get("/runs/{id}", s.handleGetRun)
		r.Get("/runs/{id}/logs", s.handleGetRunLogs)
	})

	s.router.Get("/api/ws/logs/{id}", s.handleLogsWebSocket)

	distFS, err := fs.Sub(webui.DistFS, "dist")
	if err != nil {
		panic(fmt.Sprintf("failed to get embedded fs: %v", err))
	}
	fileServer := http.FileServer(http.FS(distFS))

	s.router.Get("/*", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path == "/" {
			path = "/index.html"
		}

		if _, err := fs.Stat(distFS, strings.TrimPrefix(path, "/")); err != nil {
			path = "/index.html"
			r.URL.Path = path
		}

		fileServer.ServeHTTP(w, r)
	})
}

func (s *Server) Run(ctx context.Context) error {
	if err := s.creds.Load(); err != nil {
		return fmt.Errorf("failed to load credentials: %w", err)
	}

	addr := net.JoinHostPort(s.host, strconv.Itoa(s.port))
	fmt.Printf("Starting ingestr web UI on http://%s\n", addr)
	if !isLoopbackHost(s.host) {
		fmt.Println("WARNING: the web UI has no authentication and is listening on a non-loopback address; anyone who can reach it can read saved credentials and run jobs.")
	}

	server := &http.Server{
		Addr:    addr,
		Handler: s.router,
	}

	go func() {
		<-ctx.Done()
		_ = server.Shutdown(context.Background())
	}()

	return server.ListenAndServe()
}

func (s *Server) handleGetConnectors(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(GetConnectors())
}

func (s *Server) handleGetCredentials(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.creds.List())
}

func (s *Server) handleSaveCredential(w http.ResponseWriter, r *http.Request) {
	var cred Credential
	if err := json.NewDecoder(r.Body).Decode(&cred); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	id, err := s.creds.Add(cred)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
}

func (s *Server) handleDeleteCredential(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.creds.Delete(id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRunJob(w http.ResponseWriter, r *http.Request) {
	var req RunJobRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if err := s.resolveRunRequest(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	jobID, err := s.jobs.StartJob(r.Context(), JobSpec{
		Args:        req.IngestArgs(),
		SourceURI:   req.SourceURI,
		DestURI:     req.DestURI,
		SourceTable: req.SourceTable,
		DestTable:   req.DestTable,
		Strategy:    req.IncrementalStrategy,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"jobId": jobID})
}

func (s *Server) resolveRunRequest(req *RunJobRequest) error {
	if req.SourceCredentialID != "" {
		cred, ok := s.creds.Get(req.SourceCredentialID)
		if !ok {
			return fmt.Errorf("source credential not found")
		}
		req.SourceURI = BuildURI(cred.ConnectorID, cred.Fields)
	}
	if req.DestCredentialID != "" {
		cred, ok := s.creds.Get(req.DestCredentialID)
		if !ok {
			return fmt.Errorf("destination credential not found")
		}
		req.DestURI = BuildURI(cred.ConnectorID, cred.Fields)
	}
	if req.SourceURI == "" {
		return fmt.Errorf("source-uri is required")
	}
	if req.DestURI == "" {
		return fmt.Errorf("dest-uri is required")
	}
	// A comma-separated sourceTable selects a CDC subset, whose destination
	// tables are derived per table; copying the list here would name one
	// nonsense table.
	if req.DestTable == "" && !strings.Contains(req.SourceTable, ",") {
		req.DestTable = req.SourceTable
	}
	if req.IncrementalStrategy == "" && req.Strategy != "" {
		req.IncrementalStrategy = req.Strategy
	}
	req.Progress = "log"
	return nil
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	job, ok := s.jobs.GetJob(id)
	if !ok {
		http.Error(w, "job not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(job)
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !s.jobs.CancelJob(id) {
		http.Error(w, "job not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleLogsWebSocket(w http.ResponseWriter, r *http.Request) {
	jobID := chi.URLParam(r, "id")

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()

	logChan := s.jobs.SubscribeLogs(jobID)
	defer s.jobs.UnsubscribeLogs(jobID, logChan)

	for log := range logChan {
		if err := conn.WriteJSON(log); err != nil {
			return
		}
	}
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	// Parse pagination params
	limit := 20
	offset := 0
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 && parsed <= 100 {
			limit = parsed
		}
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	runs, total, err := s.jobs.ListRunsPaginated(r.Context(), limit, offset)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if runs == nil {
		runs = []*RunRecord{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"runs":   runs,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	run, err := s.jobs.GetRun(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(run)
}

func (s *Server) handleGetRunLogs(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	logs, err := s.jobs.GetRunLogs(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if logs == nil {
		logs = []*LogRecord{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(logs)
}
