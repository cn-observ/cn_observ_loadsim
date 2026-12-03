package main

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	serverRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "loadsim_requests_total",
		Help: "Requests answered by the server, by HTTP status code and sender.",
	}, []string{"code", "source"})

	serverDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "loadsim_request_duration_seconds",
		Help:    "Time the server took to answer a request.",
		Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
	})

	dataBytes = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "loadsim_data_bytes",
		Help: "Size of the data file. Grows with every successful request.",
	})

	dataCapacityBytes = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "loadsim_data_capacity_bytes",
		Help: "Size at which the data file counts as full.",
	})

	leakBytesPerRequest = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "loadsim_leak_bytes_per_request",
		Help: "Bytes the server keeps in memory for good on every request. Above 0 while a memory leak is injected.",
	})
)

// maxLeakBytes limits the leak per request, so a typo cannot fill the memory
// limit within seconds.
const maxLeakBytes = 1 << 20

var errFull = errors.New("data file full")

// sourceHeader names the sender of a request. Only names listed in SOURCES
// become a label value, everything else counts as unknownSource. Otherwise
// any client could create an unlimited number of time series.
const (
	sourceHeader  = "X-Loadsim-Source"
	unknownSource = "unknown"
)

type server struct {
	baseLatency time.Duration
	sources     map[string]bool

	mu       sync.Mutex
	file     *os.File
	size     int64
	capacity int64
	record   []byte

	// Injected memory leak, set at runtime through the admin endpoint. Every
	// request adds leakBytes to leaked, which is never freed, until the
	// container hits its memory limit or restarts.
	leakBytes int
	leaked    [][]byte
}

func runServer(ctx context.Context) error {
	prometheus.MustRegister(serverRequests, serverDuration, dataBytes, dataCapacityBytes, leakBytesPerRequest)

	s := &server{
		baseLatency: envDuration("BASE_LATENCY", 20*time.Millisecond),
		sources:     parseSources(env("SOURCES", "")),
		capacity:    int64(envFloat("DATA_CAPACITY_BYTES", 1<<30)),
		record:      make([]byte, int(envFloat("RECORD_BYTES", 512))),
	}
	// Random bytes, so file system compression does not hide the growth.
	crand.Read(s.record)

	dataFile := env("DATA_FILE", "data/records")
	if err := os.MkdirAll(filepath.Dir(dataFile), 0o750); err != nil {
		return err
	}
	var err error
	s.file, err = os.OpenFile(dataFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	defer s.file.Close()
	info, err := s.file.Stat()
	if err != nil {
		return err
	}
	s.size = info.Size()
	dataBytes.Set(float64(s.size))
	dataCapacityBytes.Set(float64(s.capacity))

	// The admin endpoint listens on localhost only, so it is not reachable
	// through the service, only with kubectl port-forward.
	admin := http.NewServeMux()
	admin.HandleFunc("PUT /leak", s.setLeak)
	go func() {
		if err := serve(ctx, env("ADMIN_ADDR", "127.0.0.1:8081"), admin); err != nil {
			log.Fatalf("admin: %v", err)
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/work", s.work)
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {})
	return serve(ctx, env("LISTEN_ADDR", ":8080"), mux)
}

// setLeak sets the bytes leaked per request, for example PUT /leak?bytes=64.
// 0 stops the leak. Memory already leaked stays in use until a restart.
func (s *server) setLeak(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.URL.Query().Get("bytes"))
	if err != nil || n < 0 || n > maxLeakBytes {
		http.Error(w, fmt.Sprintf("bytes must be a number from 0 to %d", maxLeakBytes), http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	s.leakBytes = n
	s.mu.Unlock()

	leakBytesPerRequest.Set(float64(n))
	log.Printf("leak set to %d bytes per request", n)
}

func (s *server) work(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	// Log-normal, because real latencies are never negative and have a long
	// tail of slow requests.
	latency := time.Duration(float64(s.baseLatency) * math.Exp(0.3*rand.NormFloat64()))
	if !sleep(r.Context(), latency) {
		return
	}

	code := http.StatusOK
	if err := s.store(); errors.Is(err, errFull) {
		code = http.StatusInsufficientStorage
	} else if err != nil {
		log.Printf("store: %v", err)
		code = http.StatusInternalServerError
	}

	w.WriteHeader(code)
	serverRequests.WithLabelValues(strconv.Itoa(code), s.source(r)).Inc()
	serverDuration.Observe(time.Since(start).Seconds())
}

// parseSources turns a comma separated list such as "a,b,c" into a set.
func parseSources(list string) map[string]bool {
	sources := map[string]bool{}
	for _, name := range strings.Split(list, ",") {
		if name = strings.TrimSpace(name); name != "" {
			sources[name] = true
		}
	}
	return sources
}

// source returns the sender named in the request header if it is a known one.
func (s *server) source(r *http.Request) string {
	if name := r.Header.Get(sourceHeader); s.sources[name] {
		return name
	}
	return unknownSource
}

func (s *server) store() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.leakBytes > 0 {
		leak := make([]byte, s.leakBytes)
		// Random bytes, so the memory is really written and counts as in use.
		crand.Read(leak)
		s.leaked = append(s.leaked, leak)
	}

	if s.size+int64(len(s.record)) > s.capacity {
		return errFull
	}
	n, err := s.file.Write(s.record)
	s.size += int64(n)
	dataBytes.Set(float64(s.size))
	return err
}
