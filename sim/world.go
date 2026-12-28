// Package sim holds the stand-ins for payment providers and the ledger they share.
//
// A stand-in must never invent a double payment that the real provider would have stopped. Where a provider's
// documentation is silent, the stand-in takes the reading that pays once (docs/PROVIDERS.md).
package sim

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Payment is one movement of money in a stand-in's ledger.
type Payment struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Kind     string `json:"kind"`  // charge, transfer, payout, refund
	Party    string `json:"party"` // who is paid, or who is charged
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
	Key      string `json:"key,omitempty"`  // the idempotency key it was asked for with
	Meta     string `json:"meta,omitempty"` // the reference the code gave it
	Call     int    `json:"call"`           // the provider call that made it (1 = the first call of the history)
	Void     bool   `json:"void,omitempty"` // cancelled, failed or fully reversed: no money moved in the end
	At       int64  `json:"at"`             // the stand-in's clock, in Unix seconds
}

// Group is what makes two payments look like the same payment.
func (p *Payment) Group() string {
	return strings.Join([]string{p.Provider, p.Kind, p.Party, p.Amount, strings.ToLower(p.Currency)}, " | ")
}

// Request is one call to a provider, already read and decoded.
type Request struct {
	Method string
	Host   string
	Path   string
	Query  url.Values
	Header http.Header
	Raw    []byte
	Body   map[string]any // JSON or form body, nested
	Call   int
}

// Response is what the stand-in answers.
type Response struct {
	Status int
	Header map[string]string
	Body   any // JSON value, or string for a raw body
}

// Hook is one webhook the provider wants to send.
type Hook struct {
	Provider string
	Type     string
	ID       string
	Body     map[string]any
}

// Provider is one stand-in.
type Provider interface {
	Name() string
	Hosts() []string
	// Handle acts on the request. The World is locked by the caller.
	Handle(w *World, r *Request) *Response
	// Route gives the request a stable name without ids, for example "POST /v1/transfers".
	Route(method, path string) string
	// Failure is the body this provider sends with a 500 or a 429.
	Failure(status int) any
	// KeyWindow is how long an idempotency key is kept.
	KeyWindow() time.Duration
	// Sign returns the headers of a webhook delivery.
	Sign(secret string, body []byte, id string, now time.Time) map[string]string
}

// KeyCheck is implemented by a provider that can tell, before acting, whether a call is only a replay.
type saved struct {
	print string
	resp  *Response
	at    time.Time
}

// World is the provider side of one history.
type World struct {
	Mu      sync.Mutex
	Ledger  []*Payment
	Hooks   []Hook
	Now     func() time.Time
	Objects map[string]map[string]any // by id
	order   []string
	keys    map[string]*saved
	seq     map[string]int
}

func NewWorld(now func() time.Time) *World {
	return &World{Now: now, Objects: map[string]map[string]any{}, keys: map[string]*saved{}, seq: map[string]int{}}
}

// ID makes the next id with this prefix. Ids are counted, so a replay sees the same ones.
func (w *World) ID(prefix string) string {
	w.seq[prefix]++
	return fmt.Sprintf("%sSim%08d", prefix, w.seq[prefix])
}

// UUID is ID for providers that use UUIDs.
func (w *World) UUID() string {
	w.seq["uuid"]++
	return fmt.Sprintf("5e700000-0000-4000-8000-%012d", w.seq["uuid"])
}

func (w *World) Put(id string, o map[string]any) map[string]any {
	if _, ok := w.Objects[id]; !ok {
		w.order = append(w.order, id)
	}
	w.Objects[id] = o
	return o
}

// Find lists objects newest first.
func (w *World) Find(match func(map[string]any) bool) []map[string]any {
	out := []map[string]any{}
	for i := len(w.order) - 1; i >= 0; i-- {
		if o := w.Objects[w.order[i]]; match(o) {
			out = append(out, o)
		}
	}
	return out
}

func (w *World) Pay(p Payment) *Payment {
	p.At = w.Now().Unix()
	w.Ledger = append(w.Ledger, &p)
	return &p
}

func (w *World) Payment(id string) *Payment {
	for _, p := range w.Ledger {
		if p.ID == id {
			return p
		}
	}
	return nil
}

func (w *World) Void(id string) {
	if p := w.Payment(id); p != nil {
		p.Void = true
	}
}

func (w *World) Emit(provider, kind, id string, body map[string]any) {
	w.Hooks = append(w.Hooks, Hook{provider, kind, id, body})
}

// Once answers from the idempotency store, or runs act and stores its answer. keep says which answers are stored;
// clash builds the answer to a key that comes back with another body.
func (w *World) Once(scope, key, print string, window time.Duration, keep func(*Response) bool, clash func() *Response, act func() *Response) *Response {
	if key == "" {
		return act()
	}
	full := scope + "\x00" + key
	if s := w.keys[full]; s != nil && w.Now().Sub(s.at) < window {
		if s.print != print {
			return clash()
		}
		return s.resp
	}
	resp := act()
	if keep(resp) {
		w.keys[full] = &saved{print, Clone(resp), w.Now()}
	}
	return resp
}

// SeenKey reports whether the key was used, expired or not.
func (w *World) SeenKey(scope, key string) (at time.Time, seen bool) {
	s := w.keys[scope+"\x00"+key]
	if s == nil {
		return time.Time{}, false
	}
	return s.at, true
}

func Clone(r *Response) *Response {
	b, err := json.Marshal(r.Body)
	if err != nil {
		return r
	}
	var v any
	_ = json.Unmarshal(b, &v)
	h := map[string]string{}
	for k, x := range r.Header {
		h[k] = x
	}
	return &Response{r.Status, h, v}
}

// Fingerprint is a stable text of a decoded body.
func Fingerprint(v any) string {
	b, _ := json.Marshal(v) // map keys are sorted
	return string(b)
}

func Str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	}
	return Fingerprint(v)
}

func Int(v any) int64 {
	f, _ := strconv.ParseFloat(Str(v), 64)
	return int64(f)
}

func Map(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func List(v any) []any {
	l, _ := v.([]any)
	return l
}

// Money writes a decimal amount the same way whatever the code sent: "10", "10.0" and 10.00 are one amount.
func Money(v any) string {
	s := strings.TrimSpace(Str(v))
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	if s == "" {
		return "0"
	}
	return s
}

// First returns the first value that is not empty.
func First(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// MetaText is a stable text of the references the code attached to a payment.
func MetaText(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+Str(m[k]))
	}
	return strings.Join(out, ", ")
}

// DecodeForm reads a[b][c]=d bodies.
func DecodeForm(raw string) map[string]any {
	out := map[string]any{}
	for _, part := range strings.Split(raw, "&") {
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		k, _ = url.QueryUnescape(k)
		v, _ = url.QueryUnescape(v)
		path := []string{k}
		if i := strings.IndexByte(k, '['); i > 0 {
			path = append([]string{k[:i]}, strings.Split(strings.TrimSuffix(k[i+1:], "]"), "][")...)
		}
		m := out
		for i, p := range path {
			if p == "" {
				p = strconv.Itoa(len(m))
				if i < len(path)-1 && len(m) > 0 { // a[][x]=1&a[][y]=2 is one entry until a name comes back
					last := strconv.Itoa(len(m) - 1)
					if prev := Map(m[last]); prev != nil && path[i+1] != "" && prev[path[i+1]] == nil {
						p = last
					}
				}
			}
			if i == len(path)-1 {
				m[p] = v
				break
			}
			next, ok := m[p].(map[string]any)
			if !ok {
				next = map[string]any{}
				m[p] = next
			}
			m = next
		}
	}
	return out
}

// Decode reads a JSON or form body.
func Decode(contentType string, raw []byte) map[string]any {
	t := strings.TrimSpace(string(raw))
	if t == "" {
		return map[string]any{}
	}
	if strings.Contains(contentType, "json") || t[0] == '{' || t[0] == '[' {
		d := json.NewDecoder(strings.NewReader(t))
		d.UseNumber()
		var v any
		if d.Decode(&v) == nil {
			if m := Map(v); m != nil {
				return m
			}
			return map[string]any{"_": v}
		}
	}
	return DecodeForm(t)
}

// All is every stand-in, in the order hosts are matched.
var All []Provider

func Register(p Provider) { All = append(All, p) }

func ForHost(host string) Provider {
	for _, p := range All {
		for _, h := range p.Hosts() {
			if h == host {
				return p
			}
		}
	}
	return nil
}

func Named(name string) Provider {
	for _, p := range All {
		if p.Name() == name {
			return p
		}
	}
	return nil
}
