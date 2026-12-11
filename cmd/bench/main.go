package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"
)

type target struct {
	name   string
	url    string
	socket string
}

type targets []target

func (t *targets) String() string { return fmt.Sprint(*t) }

func (t *targets) Set(value string) error {
	parts := strings.Split(value, "|")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("want name|url or name|url|socket, got %q", value)
	}
	next := target{name: parts[0], url: parts[1]}
	if len(parts) == 3 {
		next.socket = parts[2]
	}
	*t = append(*t, next)
	return nil
}

type headers []string

func (h *headers) String() string { return strings.Join(*h, ", ") }

func (h *headers) Set(value string) error {
	if !strings.Contains(value, ":") {
		return fmt.Errorf("want 'Key: Value', got %q", value)
	}
	*h = append(*h, value)
	return nil
}

type result struct {
	name      string
	errors    int64
	elapsed   time.Duration
	latencies []time.Duration
}

func (r result) percentile(p float64) time.Duration {
	if len(r.latencies) == 0 {
		return 0
	}
	index := int(math.Ceil(p/100*float64(len(r.latencies)))) - 1
	return r.latencies[max(0, min(index, len(r.latencies)-1))]
}

func main() {
	var ts targets
	var hs headers
	flag.Var(&ts, "target", "name|url[|unix socket path], repeatable; the first one is the baseline")
	flag.Var(&hs, "H", "request header 'Key: Value', repeatable")
	levels := flag.String("c", "1,50", "comma-separated concurrency levels")
	duration := flag.Duration("d", 10*time.Second, "measurement window per target")
	warmup := flag.Duration("warmup", 2*time.Second, "warmup per target, not recorded")
	rate := flag.Int("rate", 0, "fixed total requests per second spread over the workers; 0 sends as fast as possible")
	flag.Parse()

	concurrency, err := parseLevels(*levels)
	if err != nil || len(ts) == 0 {
		fmt.Fprintln(os.Stderr, "usage: bench -target name|url[|socket] [-target ...] [-c 1,50] [-d 10s]", err)
		os.Exit(2)
	}
	for _, c := range concurrency {
		results := make([]result, 0, len(ts))
		for _, t := range ts {
			client := newClient(t, c)
			measure(client, t, hs, c, *rate, *warmup)
			results = append(results, measure(client, t, hs, c, *rate, *duration))
			client.CloseIdleConnections()
		}
		report(os.Stdout, c, *rate, results)
	}
}

func parseLevels(raw string) ([]int, error) {
	var out []int
	for field := range strings.SplitSeq(raw, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(field))
		if err != nil || n < 1 {
			return nil, fmt.Errorf("bad concurrency %q", field)
		}
		out = append(out, n)
	}
	return out, nil
}

func newClient(t target, concurrency int) *http.Client {
	transport := &http.Transport{
		MaxIdleConns:        concurrency,
		MaxIdleConnsPerHost: concurrency,
		MaxConnsPerHost:     concurrency,
		IdleConnTimeout:     time.Minute,
		DisableCompression:  true,
	}
	if t.socket != "" {
		dialer := &net.Dialer{}
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", t.socket)
		}
	}
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func pace(rate, concurrency, worker int) (func(), func()) {
	if rate <= 0 {
		return func() {}, func() {}
	}
	interval := time.Duration(float64(time.Second) * float64(concurrency) / float64(rate))
	time.Sleep(interval * time.Duration(worker) / time.Duration(concurrency))
	ticker := time.NewTicker(interval)
	return func() { <-ticker.C }, ticker.Stop
}

func measure(client *http.Client, t target, hs headers, concurrency, rate int, window time.Duration) result {
	samples := make([][]time.Duration, concurrency)
	var failures atomic.Int64
	start := time.Now()
	deadline := start.Add(window)
	var wg sync.WaitGroup
	for worker := range concurrency {
		wg.Go(func() {
			own := make([]time.Duration, 0, 1<<16)
			wait, stop := pace(rate, concurrency, worker)
			defer stop()
			for time.Now().Before(deadline) {
				wait()
				began := time.Now()
				if err := hit(client, t.url, hs); err != nil {
					failures.Add(1)
					continue
				}
				own = append(own, time.Since(began))
			}
			samples[worker] = own
		})
	}
	wg.Wait()
	latencies := slices.Concat(samples...)
	slices.Sort(latencies)
	return result{name: t.name, errors: failures.Load(), elapsed: time.Since(start), latencies: latencies}
}

func hit(client *http.Client, url string, hs headers) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	for _, h := range hs {
		key, value, _ := strings.Cut(h, ":")
		req.Header.Set(strings.TrimSpace(key), strings.TrimSpace(value))
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(io.Discard, resp.Body)
	closeErr := resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return errors.Join(copyErr, closeErr)
}

func micros(d time.Duration) string {
	return strconv.FormatFloat(float64(d)/float64(time.Microsecond), 'f', 0, 64) + "µs"
}

func delta(d, base time.Duration) string {
	diff := float64(d-base) / float64(time.Microsecond)
	return strconv.FormatFloat(diff, 'f', 0, 64) + "µs"
}

func report(w io.Writer, concurrency, rate int, results []result) {
	mode := "closed loop, as fast as possible"
	if rate > 0 {
		mode = "open loop at " + strconv.Itoa(rate) + " req/s"
	}
	fmt.Fprintf(w, "\nconcurrency=%d, %s (baseline: %s)\n", concurrency, mode, results[0].name)
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(table, "target\treqs\trps\tp50\tp90\tp99\tp99.9\tmax\terrors\tΔp50\tΔp99\tΔp99.9\t")
	base := results[0]
	for _, r := range results {
		rps := float64(len(r.latencies)) / r.elapsed.Seconds()
		fmt.Fprintf(table, "%s\t%d\t%.0f\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t\n",
			r.name, len(r.latencies), rps,
			micros(r.percentile(50)), micros(r.percentile(90)), micros(r.percentile(99)), micros(r.percentile(99.9)), micros(r.percentile(100)),
			r.errors,
			delta(r.percentile(50), base.percentile(50)), delta(r.percentile(99), base.percentile(99)), delta(r.percentile(99.9), base.percentile(99.9)),
		)
	}
	_ = table.Flush()
}
