// Package webui serves Hufu's single-operator browser interface.
package webui

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/utils"
)

//go:embed static/*
var assets embed.FS

var taskID = regexp.MustCompile(`^[a-f0-9-]{36}$`)

type Commands struct {
	Teams    func(context.Context) ([]string, error)
	Results  func(context.Context, []string) (json.RawMessage, error)
	Executor Executor
}

type Server struct {
	mux      *http.ServeMux
	jobs     *jobQueue
	commands Commands
	password [32]byte
}

type Options struct {
	StateDir    string
	ProjectRoot string
	Password    string
	Commands    Commands
	Acknowledge bool
	Clock       Clock
	Limits      Limits
}

type Limits struct {
	MaxPendingJobs      int
	MaxTerminalJobs     int
	MaxQuotaWaitsPerJob int
	MaxTotalQuotaWait   time.Duration
	LeaseRetryInterval  time.Duration
}

// New opens and reconciles the queue while the caller holds the state root's serve lock.
func New(ctx context.Context, opts Options) (*Server, error) {
	store, err := newJobQueue(ctx, opts)
	if err != nil {
		return nil, err
	}
	s := &Server{
		mux: http.NewServeMux(), jobs: store, commands: opts.Commands,
		password: sha256.Sum256([]byte(opts.Password)),
	}
	fileServer := http.FileServerFS(assets)
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, assets, "static/index.html")
	})
	s.mux.Handle("GET /static/app.js", fileServer)
	s.mux.Handle("GET /static/style.css", fileServer)
	s.mux.HandleFunc("GET /api/teams", s.teams)
	s.mux.HandleFunc("GET /api/jobs", s.listJobs)
	s.mux.HandleFunc("POST /api/jobs", s.submit)
	s.mux.HandleFunc("POST /api/jobs/{id}/cancel", s.cancelJob)
	s.mux.HandleFunc("GET /api/results", s.results)
	return s, nil
}

func (s *Server) Done() <-chan struct{} { return s.jobs.done }

func (s *Server) Wait() error {
	<-s.Done()
	return s.jobs.err
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	user, password, ok := r.BasicAuth()
	hash := sha256.Sum256([]byte(password))
	if !ok || user != "hufu" || subtle.ConstantTimeCompare(s.password[:], hash[:]) != 1 {
		w.Header().Set("WWW-Authenticate", `Basic realm="Hufu", charset="UTF-8"`)
		writeError(w, http.StatusUnauthorized, errors.New("sign in as hufu"))
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) teams(w http.ResponseWriter, r *http.Request) {
	teams, err := s.commands.Teams(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, teams)
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	items, err := s.jobs.list(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func sameOriginJSON(r *http.Request) bool {
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return contentType == "application/json" && r.Header.Get("X-Hufu-Request") == "web" && r.Header.Get("Sec-Fetch-Site") != "cross-site"
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request) {
	if !sameOriginJSON(r) {
		writeError(w, http.StatusForbidden, errors.New("same-origin JSON request required"))
		return
	}
	var input struct {
		ID     string `json:"id"`
		Team   string `json:"team"`
		Prompt string `json:"prompt"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeError(w, http.StatusBadRequest, errors.New("invalid task request"))
		return
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, errors.New("expected one task request"))
		return
	}
	input.Prompt = strings.TrimSpace(input.Prompt)
	if !taskID.MatchString(input.ID) || input.Prompt == "" || len(input.Prompt) > 16<<10 || strings.ContainsRune(input.Prompt, 0) {
		writeError(w, http.StatusBadRequest, errors.New("task ID and a prompt of at most 16 KiB are required"))
		return
	}
	teams, err := s.commands.Teams(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	if !slices.Contains(teams, input.Team) {
		writeError(w, http.StatusBadRequest, errors.New("select a discovered team"))
		return
	}
	job, err := s.jobs.submit(r.Context(), Job{ID: input.ID, Team: input.Team, Prompt: input.Prompt})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errDuplicateID) || errors.Is(err, errQueuePaused) || errors.Is(err, errQueueFull) {
			status = http.StatusConflict
		}
		writeError(w, status, err)
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	if !sameOriginJSON(r) {
		writeError(w, http.StatusForbidden, errors.New("same-origin JSON request required"))
		return
	}
	job, pending, err := s.jobs.cancel(r.Context(), r.PathValue("id"))
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errJobNotFound) {
			status = http.StatusNotFound
		}
		writeError(w, status, err)
		return
	}
	status := http.StatusOK
	if pending {
		status = http.StatusAccepted
	}
	writeJSON(w, status, job)
}

func (s *Server) results(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	operation, id := query.Get("operation"), query.Get("id")
	args := []string{"results", operation, "--all-branches", "--output", "json"}
	switch operation {
	case "runs", "list":
		if operation == "list" {
			args = append(args, "--status=done,error,blocked,skipped,protocol_incomplete")
		}
		if cursor := query.Get("cursor"); cursor != "" {
			args = append(args, "--cursor="+cursor)
		}
		if run := query.Get("run"); run != "" {
			args = append(args, "--run="+run)
		}
	case "show", "report", "invocation":
		if id == "" || len(id) > 256 || strings.HasPrefix(id, "-") {
			writeError(w, http.StatusBadRequest, errors.New("a result identifier is required"))
			return
		}
	default:
		writeError(w, http.StatusBadRequest, fmt.Errorf("unknown history operation %q", operation))
		return
	}
	if team := query.Get("team"); team != "" {
		args = append(args, "--team="+team)
	}
	if id != "" && (operation == "show" || operation == "report" || operation == "invocation") {
		args = append(args, "--", id)
	}
	result, err := s.commands.Results(r.Context(), args)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": utils.RedactSecrets(err.Error())})
}
