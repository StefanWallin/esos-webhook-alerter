// Package history provides the data source abstraction over the uptime
// history written by the recorder: the latest status per check, the outage
// start time and 24 h ratios for the digest. Two backends exist:
// OpenSearch/Elasticsearch and the JSONL history file.
package history

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// esTimeout bounds every ES round trip (rest of the transport budget comes
// from the shared clients below).
const esTimeout = 15 * time.Second

// HTTP clients are cached per TLS mode. A fresh Transport per request never
// closes its idle connections (zero-value IdleConnTimeout), which leaks one
// socket + readLoop goroutine per query until memory exhaustion (this
// OOMKilled the cluster alerter daily before the fix).
var (
	esClientSecureOnce   sync.Once
	esClientInsecureOnce sync.Once
	esClientSecure       *http.Client
	esClientInsecure     *http.Client
)

// esHTTPClient returns the process-wide client for the requested TLS mode.
func esHTTPClient(insecure bool) *http.Client {
	if insecure {
		esClientInsecureOnce.Do(func() {
			esClientInsecure = &http.Client{
				Timeout: esTimeout,
				Transport: &http.Transport{
					Proxy:               http.ProxyFromEnvironment,
					TLSClientConfig:     &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed endpoints are the expected mode
					MaxIdleConns:        10,
					MaxIdleConnsPerHost: 10,
					IdleConnTimeout:     90 * time.Second,
				},
			}
		})
		return esClientInsecure
	}
	esClientSecureOnce.Do(func() {
		esClientSecure = &http.Client{
			Timeout: esTimeout,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				MaxIdleConns:        10,
				MaxIdleConnsPerHost: 10,
				IdleConnTimeout:     90 * time.Second,
			},
		}
	})
	return esClientSecure
}

// Latest is the most recent recorded result for a check.
type Latest struct {
	Status string // OK | DOWN
	Detail string
	At     time.Time
}

// Stats is the rolling-window document ratio for one check id.
type Stats struct {
	Total int
	OK    int
}

// Source reads recorded uptime data.
type Source interface {
	Latest(ctx context.Context, id string) (Latest, error)
	// OutageStart returns the first DOWN document for id after `since`
	// (or after the most recent OK when since is zero). ok=false when the
	// check has no DOWN document in the window.
	OutageStart(ctx context.Context, id string, since time.Time) (time.Time, bool, error)
	// Stats24h returns total/OK doc counts per check id for the last 24 h.
	Stats24h(ctx context.Context, index string, window time.Duration) (map[string]Stats, error)
}

// ---------------------------------------------------------------- OpenSearch

type ES struct {
	URL      string
	Index    string
	Insecure bool
	User     string
	Password string
}

func (e ES) do(ctx context.Context, method, path string, body any) ([]byte, error) {
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(e.URL, "/")+path, strings.NewReader(string(payload)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.User != "" || e.Password != "" {
		req.SetBasicAuth(e.User, e.Password)
	}
	resp, err := esHTTPClient(e.Insecure).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return data, fmt.Errorf("es %s: HTTP %d: %.300s", method, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, nil
}

// Latest implements Source.Latest.
func (e ES) Latest(ctx context.Context, id string) (Latest, error) {
	q := map[string]any{
		"size": 1,
		"sort": []any{map[string]any{"@timestamp": map[string]any{"order": "desc"}}},
		"query": map[string]any{
			"term": map[string]any{"name.keyword": id},
		},
		"_source": []string{"status", "detail", "@timestamp"},
	}
	data, err := e.do(ctx, http.MethodPost, "/"+e.Index+"/_search", q)
	if err != nil {
		return Latest{}, err
	}
	var resp struct {
		Hits struct {
			Hits []struct {
				Source struct {
					Status    string `json:"status"`
					Detail    string `json:"detail"`
					Timestamp string `json:"@timestamp"`
				} `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return Latest{}, err
	}
	if len(resp.Hits.Hits) == 0 {
		return Latest{}, nil
	}
	at, err := time.Parse(time.RFC3339, resp.Hits.Hits[0].Source.Timestamp)
	if err != nil {
		return Latest{}, fmt.Errorf("latest timestamp %q: %w", resp.Hits.Hits[0].Source.Timestamp, err)
	}
	return Latest{Status: resp.Hits.Hits[0].Source.Status, Detail: resp.Hits.Hits[0].Source.Detail, At: at}, nil
}

// OutageStart implements Source.OutageStart: the first DOWN document after
// the most recent OK document (after `since` when given).
func (e ES) OutageStart(ctx context.Context, id string, since time.Time) (time.Time, bool, error) {
	if since.IsZero() {
		q := map[string]any{
			"size": 1,
			"sort": []any{map[string]any{"@timestamp": map[string]any{"order": "desc"}}},
			"query": map[string]any{
				"bool": map[string]any{
					"filter": []any{
						map[string]any{"term": map[string]any{"name.keyword": id}},
						map[string]any{"term": map[string]any{"status.keyword": "OK"}},
					},
				},
			},
			"_source": []string{"@timestamp"},
		}
		data, err := e.do(ctx, http.MethodPost, "/"+e.Index+"/_search", q)
		if err != nil {
			return time.Time{}, false, err
		}
		var resp struct {
			Hits struct {
				Hits []struct {
					Source struct {
						Timestamp string `json:"@timestamp"`
					} `json:"_source"`
				} `json:"hits"`
			} `json:"hits"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return time.Time{}, false, err
		}
		if len(resp.Hits.Hits) == 0 {
			// no OK at all in recent history: look 7 days back for the
			// beginning of the outage
			since = time.Now().Add(-7 * 24 * time.Hour)
		} else {
			at, perr := time.Parse(time.RFC3339, resp.Hits.Hits[0].Source.Timestamp)
			if perr != nil {
				return time.Time{}, false, perr
			}
			since = at
		}
	}
	q := map[string]any{
		"size": 0,
		"query": map[string]any{
			"bool": map[string]any{
				"filter": []any{
					map[string]any{"term": map[string]any{"name.keyword": id}},
					map[string]any{"term": map[string]any{"status.keyword": "DOWN"}},
					map[string]any{"range": map[string]any{"@timestamp": map[string]any{"gt": since.Format(time.RFC3339)}}},
				},
			},
		},
		"aggs": map[string]any{
			"start": map[string]any{"min": map[string]any{"field": "@timestamp"}},
		},
	}
	data, err := e.do(ctx, http.MethodPost, "/"+e.Index+"/_search", q)
	if err != nil {
		return time.Time{}, false, err
	}
	var resp struct {
		Aggregations struct {
			Start struct {
				Value float64 `json:"value"`
			} `json:"start"`
		} `json:"aggregations"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return time.Time{}, false, err
	}
	if resp.Aggregations.Start.Value == 0 {
		return time.Time{}, false, nil
	}
	return time.UnixMilli(int64(resp.Aggregations.Start.Value)), true, nil
}

// Stats24h implements Source.Stats24h.
func (e ES) Stats24h(ctx context.Context, index string, window time.Duration) (map[string]Stats, error) {
	q := map[string]any{
		"size": 0,
		"query": map[string]any{
			"range": map[string]any{"@timestamp": map[string]any{"gte": fmt.Sprintf("now-%ds", int(window.Seconds()))}},
		},
		"aggs": map[string]any{
			"probes": map[string]any{
				"terms": map[string]any{"field": "name.keyword", "size": 200},
				"aggs": map[string]any{
					"ok": map[string]any{"filter": map[string]any{"term": map[string]any{"status.keyword": "OK"}}},
				},
			},
		},
	}
	data, err := e.do(ctx, http.MethodPost, "/"+index+"/_search", q)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Aggregations struct {
			Probes struct {
				Buckets []struct {
					Key      string `json:"key"`
					DocCount int    `json:"doc_count"`
					OK       struct {
						DocCount int `json:"doc_count"`
					} `json:"ok"`
				} `json:"buckets"`
			} `json:"probes"`
		} `json:"aggregations"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	out := map[string]Stats{}
	for _, b := range resp.Aggregations.Probes.Buckets {
		out[b.Key] = Stats{Total: b.DocCount, OK: b.OK.DocCount}
	}
	return out, nil
}

// --------------------------------------------------------------------- JSONL

// JSONL reads the recorder's JSONL history file.
type JSONL struct {
	Path string
}

type jsonlDoc struct {
	TS     int64  `json:"ts"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

func (j JSONL) docs() ([]jsonlDoc, error) {
	data, err := os.ReadFile(j.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := []jsonlDoc{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var d jsonlDoc
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			continue // tolerate garbage/truncated lines
		}
		out = append(out, d)
	}
	return out, nil
}

// Latest implements Source.Latest.
func (j JSONL) Latest(ctx context.Context, id string) (Latest, error) {
	docs, err := j.docs()
	if err != nil {
		return Latest{}, err
	}
	var best Latest
	for _, d := range docs {
		if d.Name != id {
			continue
		}
		at := time.Unix(d.TS, 0)
		if at.After(best.At) {
			best = Latest{Status: strings.ToUpper(d.Status), Detail: d.Detail, At: at}
		}
	}
	return best, nil
}

// OutageStart implements Source.OutageStart: the first DOWN document after
// the most recent OK document. `since` is only a floor hint for the
// OpenSearch backend's window; the returned value is authoritative when ok.
func (j JSONL) OutageStart(ctx context.Context, id string, since time.Time) (time.Time, bool, error) {
	docs, err := j.docs()
	if err != nil {
		return time.Time{}, false, err
	}
	// chronological walk: the current outage start is the first DOWN after
	// the most recent OK (a later OK closes any earlier outage)
	var lastOK time.Time
	var start time.Time
	for _, d := range docs {
		if d.Name != id {
			continue
		}
		at := time.Unix(d.TS, 0)
		if strings.EqualFold(d.Status, "ok") {
			if at.After(lastOK) {
				lastOK = at
				start = time.Time{} // a later OK closes earlier outages
			}
			continue
		}
		if strings.EqualFold(d.Status, "down") {
			if !at.Before(lastOK) && (start.IsZero() || at.Before(start)) {
				if since.IsZero() || at.After(since) {
					start = at
				}
			}
		}
	}
	if start.IsZero() {
		return time.Time{}, false, nil
	}
	return start, true, nil
}

// Stats24h implements Source.Stats24h.
func (j JSONL) Stats24h(ctx context.Context, index string, window time.Duration) (map[string]Stats, error) {
	docs, err := j.docs()
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().Add(-window)
	out := map[string]Stats{}
	for _, d := range docs {
		at := time.Unix(d.TS, 0)
		if at.Before(cutoff) {
			continue
		}
		s := out[d.Name]
		s.Total++
		if strings.EqualFold(d.Status, "ok") {
			s.OK++
		}
		out[d.Name] = s
	}
	return out, nil
}
