package sim

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Custom is a stand-in that a project describes itself in pays-once.json, for a provider the tool does not know.
// What it is told about the provider's keys decides what counts as a double payment, so "source" says where that is written.
type Custom struct {
	ID        string   `json:"name"`
	At        []string `json:"hosts"`
	Source    string   `json:"source"`               // the page that says how the provider treats repeats
	KeyHeader string   `json:"key_header,omitempty"` // empty: the provider documents no idempotency header
	KeyField  string   `json:"key_field,omitempty"`  // or a field in the body, for example "reference"
	KeyHours  float64  `json:"key_hours,omitempty"`  // default 24
	Clash     int      `json:"clash,omitempty"`      // the status for a key that is used again: 0 answers with the first result
	Routes    []Route  `json:"routes"`
}

// Route is one endpoint. A route with a kind moves money.
type Route struct {
	Method   string            `json:"method"`
	Path     string            `json:"path"` // "/v1/transfers/{id}"
	Kind     string            `json:"kind,omitempty"`
	Party    string            `json:"party,omitempty"`    // where the body names who is paid: "destination.account"
	Amount   string            `json:"amount,omitempty"`   // the same for the amount
	Currency string            `json:"currency,omitempty"` // the same, or a fixed "=USD"
	Meta     string            `json:"meta,omitempty"`     // a reference the code gives
	Status   int               `json:"status,omitempty"`   // default 200
	Reply    any               `json:"reply,omitempty"`    // "$id", "$now", "$path.id" and "$body.x.y" are filled in; without it the body is sent back with an id
	Once     string            `json:"once,omitempty"`     // a guard that never expires: what this names ("$path.id", "quote_id") is paid only once
	Headers  map[string]string `json:"headers,omitempty"`  // of the answer
	Saves    bool              `json:"saves,omitempty"`    // keep the reply, so that "$saved" can answer a later read by id
}

func (c *Custom) Check() error {
	switch {
	case c.ID == "" || len(c.At) == 0 || len(c.Routes) == 0:
		return fmt.Errorf("a stand-in needs a name, hosts and routes")
	case c.Source == "":
		return fmt.Errorf(`stand-in %q needs a "source": the page that says how the provider treats a repeated request`, c.ID)
	}
	return nil
}

func (c *Custom) Name() string    { return c.ID }
func (c *Custom) Hosts() []string { return c.At }
func (c *Custom) KeyWindow() time.Duration {
	h := c.KeyHours
	if h == 0 {
		h = 24
	}
	return time.Duration(h * float64(time.Hour))
}

func (c *Custom) Sign(secret string, body []byte, id string, now time.Time) map[string]string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return map[string]string{"X-Signature": hex.EncodeToString(m.Sum(nil)), "X-Event-Id": id}
}

func (c *Custom) Failure(status int) any {
	text := http.StatusText(status)
	return map[string]any{"error": map[string]any{"code": strings.ToLower(strings.ReplaceAll(text, " ", "_")), "message": text}, "message": text}
}

func pathMatch(pattern, path string) (map[string]any, bool) {
	a, b := strings.Split(strings.Trim(pattern, "/"), "/"), strings.Split(strings.Trim(path, "/"), "/")
	if len(a) != len(b) {
		return nil, false
	}
	got := map[string]any{}
	for i := range a {
		if strings.HasPrefix(a[i], "{") {
			got[strings.Trim(a[i], "{}")] = b[i]
		} else if a[i] != b[i] {
			return nil, false
		}
	}
	return got, true
}

func (c *Custom) match(method, path string) (*Route, map[string]any) {
	for i := range c.Routes {
		if r := &c.Routes[i]; strings.EqualFold(r.Method, method) {
			if got, ok := pathMatch(r.Path, path); ok {
				return r, got
			}
		}
	}
	return nil, nil
}

var idLike = regexp.MustCompile(`[0-9]`)

func (c *Custom) Route(method, path string) string {
	if r, _ := c.match(method, path); r != nil {
		return method + " " + r.Path
	}
	seg := strings.Split(path, "/")
	for i, s := range seg {
		if len(s) > 3 && idLike.MatchString(s) {
			seg[i] = "{id}"
		}
	}
	return method + " " + strings.Join(seg, "/")
}

// At follows "a.b.0.c" into a decoded body.
func At(v any, path string) any {
	if path == "" {
		return nil
	}
	for _, k := range strings.Split(path, ".") {
		if l := List(v); l != nil {
			i := int(Int(k))
			if i >= len(l) {
				return nil
			}
			v = l[i]
			continue
		}
		v = Map(v)[k]
	}
	return v
}

func (c *Custom) Handle(w *World, r *Request) *Response {
	route, path := c.match(r.Method, r.Path)
	if route == nil {
		return &Response{Status: 404, Body: c.Failure(404)}
	}
	act := func() *Response {
		id := w.ID(strings.ToLower(First(route.Kind, "obj")) + "_")
		pick := func(where string) string {
			if fixed, ok := strings.CutPrefix(where, "="); ok {
				return fixed
			}
			if p, ok := strings.CutPrefix(where, "$path."); ok {
				return Str(path[p])
			}
			return Str(At(r.Body, where))
		}
		var fill func(any) any
		fill = func(v any) any {
			switch x := v.(type) {
			case string:
				switch {
				case x == "$id":
					return id
				case x == "$now":
					return w.Now().UTC().Format(time.RFC3339)
				case x == "$body":
					return r.Body
				case strings.HasPrefix(x, "$body."):
					return At(r.Body, x[6:])
				case strings.HasPrefix(x, "$path."):
					return path[x[6:]]
				}
			case map[string]any:
				out := map[string]any{}
				for k, y := range x {
					out[k] = fill(y)
				}
				return out
			case []any:
				out := []any{}
				for _, y := range x {
					out = append(out, fill(y))
				}
				return out
			}
			return v
		}
		var body any
		switch {
		case route.Reply == "$saved":
			for _, v := range path {
				if o := w.Objects[c.ID+":"+Str(v)]; o != nil {
					return &Response{Status: 200, Body: o}
				}
			}
			return &Response{Status: 404, Body: c.Failure(404)}
		case route.Reply != nil:
			body = fill(route.Reply)
		default:
			m := map[string]any{"id": id, "created_at": w.Now().UTC().Format(time.RFC3339)}
			for k, v := range r.Body {
				if k != "id" {
					m[k] = v
				}
			}
			body = m
		}
		if route.Kind != "" {
			key := First(r.Header.Get(c.KeyHeader), Str(At(r.Body, c.KeyField)))
			w.Pay(Payment{ID: id, Provider: c.ID, Kind: route.Kind, Party: First(pick(route.Party), "the same person"), Amount: Money(pick(route.Amount)), Currency: pick(route.Currency), Meta: pick(route.Meta), Key: key, Call: r.Call})
		}
		if m := Map(body); m != nil && route.Saves {
			w.Put(c.ID+":"+id, m)
		}
		return &Response{Status: int(First2(int64(route.Status), 200)), Header: route.Headers, Body: body}
	}
	if route.Kind == "" {
		return act()
	}
	keys := []string{} // a provider may know a repeat by its header, by a field, or by either
	if c.KeyHeader != "" {
		keys = append(keys, r.Header.Get(c.KeyHeader))
	}
	if c.KeyField != "" {
		keys = append(keys, Str(At(r.Body, c.KeyField)))
	}
	key := First(keys...)
	again := func() *Response { return &Response{Status: int(First2(int64(c.Clash), 409)), Body: c.Failure(409)} }
	if c.Clash != 0 {
		for _, k := range keys {
			if at, seen := w.SeenKey(c.ID, k); k != "" && seen && w.Now().Sub(at) < c.KeyWindow() {
				return again()
			}
		}
	}
	if route.Once != "" {
		thing, _ := strings.CutPrefix(route.Once, "$path.")
		v := Str(path[thing])
		if v == "" {
			v = Str(At(r.Body, route.Once))
		}
		mark := c.ID + " once " + route.Path + " " + v
		if v != "" && w.Objects[mark] != nil {
			return again()
		}
		pay := act
		act = func() *Response { w.Put(mark, map[string]any{"id": mark}); return pay() }
	}
	if len(keys) == 2 && keys[0] != "" && keys[1] != "" {
		// Known under both: the field finds the repeat when the header is new.
		inner := act
		act = func() *Response {
			return w.Once(c.ID, keys[1], r.Path+Fingerprint(r.Body), c.KeyWindow(), func(x *Response) bool { return x.Status < 400 }, again, inner)
		}
	}
	return w.Once(c.ID, key, r.Path+Fingerprint(r.Body), c.KeyWindow(), func(x *Response) bool { return x.Status < 400 }, again, act)
}

// First2 returns the first number that is not zero.
func First2(a, b int64) int64 {
	if a != 0 {
		return a
	}
	return b
}

// Use adds a project's own stand-ins, in place of earlier ones of the same name.
func Use(list []*Custom) {
	for _, c := range list {
		kept := []Provider{c} // first, so that a project can describe a host the tool also knows
		for _, p := range All {
			if p.Name() != c.ID {
				kept = append(kept, p)
			}
		}
		All = kept
	}
}
