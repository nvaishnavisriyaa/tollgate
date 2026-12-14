// Command loadgen sends concurrent chat requests and reports throughput and
// latency percentiles. Point it at the gateway, then directly at a mock, and
// the difference is the latency the gateway adds.
package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

func main() {
	target := flag.String("url", "http://localhost:8080/v1/chat/completions", "endpoint to hit")
	key := flag.String("key", "demo-key-loadtest", "bearer key (ignored by mocks)")
	n := flag.Int("n", 5000, "total requests")
	c := flag.Int("c", 32, "concurrent workers")
	flag.Parse()
	if *n < 1 || *c < 1 {
		fmt.Fprintln(os.Stderr, "loadgen: -n and -c must be at least 1")
		os.Exit(2)
	}

	body := `{"model":"mock-llm","messages":[{"role":"user","content":"benchmark request"}]}`
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{MaxIdleConns: *c * 2, MaxIdleConnsPerHost: *c * 2, Proxy: nil},
	}

	jobs := make(chan struct{}, *n)
	for i := 0; i < *n; i++ {
		jobs <- struct{}{}
	}
	close(jobs)

	var mu sync.Mutex
	lat := make([]time.Duration, 0, *n)
	codes := map[string]int{}
	var firstErr error
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < *c; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				req, _ := http.NewRequest(http.MethodPost, *target, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+*key)
				req.Header.Set("Content-Type", "application/json")
				t0 := time.Now()
				resp, err := client.Do(req)
				d := time.Since(t0)
				code := "error"
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
				} else {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					code = fmt.Sprint(resp.StatusCode)
				}
				mu.Lock()
				lat = append(lat, d)
				codes[code]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	total := time.Since(start)

	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	pct := func(p float64) time.Duration {
		if len(lat) == 0 {
			return 0
		}
		return lat[int(float64(len(lat)-1)*p)]
	}
	fmt.Fprintf(os.Stdout, "target       %s\nrequests     %d (concurrency %d)\nduration     %v\nthroughput   %.0f req/s\n",
		*target, *n, *c, total.Round(time.Millisecond), float64(*n)/total.Seconds())
	fmt.Printf("latency      p50 %v | p90 %v | p99 %v | max %v\n", pct(.5), pct(.9), pct(.99), pct(1))
	fmt.Printf("status codes %v\n", codes)
	if firstErr != nil {
		fmt.Printf("first error  %v\n", firstErr)
	}
}
