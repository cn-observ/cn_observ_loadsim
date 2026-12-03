package main

import (
	"context"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	loadgenRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "loadsim_loadgen_requests_total",
		Help: "Requests sent by the load generator, by HTTP status code or error.",
	}, []string{"code"})

	loadgenTargetRate = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "loadsim_loadgen_target_rate",
		Help: "Requests per second the load generator currently aims for.",
	})
)

func runLoadgen(ctx context.Context) error {
	target := env("TARGET_URL", "")
	if target == "" {
		return fmt.Errorf("TARGET_URL missing")
	}
	location, err := time.LoadLocation(env("TIMEZONE", "Europe/Zurich"))
	if err != nil {
		return err
	}
	peakRate := envFloat("PEAK_RATE", 5)
	// Name sent to the server with every request, so it can count per sender.
	source := env("SOURCE", "")
	prometheus.MustRegister(loadgenRequests, loadgenTargetRate)

	// A fixed shift per pod name makes replicas ramp up and down at slightly
	// different times, so the total changes smoothly instead of in steps.
	hostname, _ := os.Hostname()
	shift := profileShift(hostname, envDuration("PROFILE_JITTER", 45*time.Minute))
	log.Printf("profile shifted by %s", shift)

	go generate(ctx, target, source, location, shift, peakRate)

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {})
	return serve(ctx, env("LISTEN_ADDR", ":8080"), mux)
}

func profileShift(name string, jitter time.Duration) time.Duration {
	h := fnv.New32a()
	h.Write([]byte(name))
	u := float64(h.Sum32()) / math.MaxUint32
	return time.Duration((2*u - 1) * float64(jitter))
}

func generate(ctx context.Context, target, source string, location *time.Location,
	shift time.Duration, peakRate float64) {

	client := &http.Client{Timeout: 10 * time.Second}
	drift := noise{last: time.Now()}

	for ctx.Err() == nil {
		now := time.Now()
		local := now.In(location).Add(-shift)
		rate := peakRate *
			dailyFactor(local) *
			weekFactor(local) *
			drift.next(now)
		loadgenTargetRate.Set(rate)

		// Exponential waits give Poisson arrivals like many independent
		// users. Long waits are cut to one second so a changed rate takes
		// effect quickly. This is still exact, because the exponential
		// distribution has no memory.
		wait := rand.ExpFloat64() / rate
		if rate <= 0 || wait > 1 {
			sleep(ctx, time.Second)
			continue
		}
		if !sleep(ctx, time.Duration(wait*float64(time.Second))) {
			return
		}
		go send(ctx, client, target, source)
	}
}

func send(ctx context.Context, client *http.Client, target, source string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		log.Printf("request: %v", err)
		return
	}
	if source != "" {
		req.Header.Set(sourceHeader, source)
	}
	resp, err := client.Do(req)
	if err != nil {
		loadgenRequests.WithLabelValues("error").Inc()
		return
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	loadgenRequests.WithLabelValues(strconv.Itoa(resp.StatusCode)).Inc()
}
