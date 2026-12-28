package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type site struct {
	file string
	line int
	text string
}

var skipDirs = map[string]bool{"node_modules": true, ".git": true, "vendor": true, ".venv": true, "venv": true, "dist": true, "build": true, "target": true, "__pycache__": true, ".next": true, "coverage": true, "tmp": true}
var codeFile = regexp.MustCompile(`\.(m?[jt]sx?|cjs|cts|mts|py|rb|php|go|java|kt|cs|ex|exs|rs)$`)

// payCalls finds the lines that ask a provider for money.
var payCalls = map[string]map[string]*regexp.Regexp{
	"stripe": {
		"transfer": regexp.MustCompile(`(?i)transfers?\s*(\.|::|->)\s*(create|new)|/v1/transfers|transfer\.New\(`),
		"payout":   regexp.MustCompile(`(?i)payouts?\s*(\.|::|->)\s*(create|new)|/v1/payouts`),
		"refund":   regexp.MustCompile(`(?i)refunds?\s*(\.|::|->)\s*(create|new)|/v1/refunds`),
		"charge":   regexp.MustCompile(`(?i)(charges?|payment_?intents?)\s*(\.|::|->)\s*(create|new|confirm|capture)|/v1/(charges|payment_intents)|invoices?\s*(\.|::|->)\s*pay`),
	},
	"paypal":   {"": regexp.MustCompile(`/v[12]/(payments/payouts|checkout/orders|payments/captures|payments/authorizations)|PayoutsPostRequest|OrdersCaptureRequest|CapturesRefundRequest|AuthorizationsCaptureRequest|\.(ordersCapture|captureOrder|capturesRefund|refundCapturedPayment|captureAuthorizedPayment)\(`)},
	"bridge":   {"": regexp.MustCompile(`(?i)bridge\.xyz|/v0/transfers|['"/]transfers['"/]`)},
	"coinbase": {"": regexp.MustCompile(`(?i)/v2/accounts/|/transactions['"\x60]|sendTransaction|\.transfer\(|send_transaction`)},
}

func scan(dir string, re *regexp.Regexp, most int) []site {
	out := []site{}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if skipDirs[d.Name()] && p != dir {
				return filepath.SkipDir
			}
			return nil
		}
		if !codeFile.MatchString(p) || len(out) >= most {
			return nil
		}
		if st, err := d.Info(); err != nil || st.Size() > 1<<20 {
			return nil
		}
		b, _ := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		for i, l := range strings.Split(string(b), "\n") {
			if t := strings.TrimSpace(l); re.MatchString(l) && !strings.HasPrefix(t, "//") && !strings.HasPrefix(t, "#") && !strings.HasPrefix(t, "*") {
				out = append(out, site{rel, i + 1, t})
			}
		}
		return nil
	})
	return out
}

func locate(dir, provider, kind, field string) (where, code string) {
	m := payCalls[provider]
	re := m[kind]
	if re == nil {
		re = m[""]
	}
	if re == nil {
		return "", ""
	}
	found := scan(dir, re, 6)
	for _, built := range []string{"dist", "build"} { // a published package has only its built files
		if len(found) == 0 {
			for _, s := range scan(filepath.Join(dir, built), re, 3) {
				found = append(found, site{built + "/" + s.file, s.line, s.text})
			}
		}
	}
	if len(found) == 0 {
		return "", ""
	}
	parts := []string{}
	for _, s := range found {
		parts = append(parts, fmt.Sprintf("%s:%d", s.file, s.line))
	}
	return strings.Join(parts, ", "), example(filepath.Ext(found[0].file), provider, kind, field)
}

// example shows the fix in the project's own language.
func example(ext, provider, kind, field string) string {
	res := map[string]string{"transfer": "transfers", "payout": "payouts", "refund": "refunds", "charge": "paymentIntents"}[kind]
	if provider == "stripe" {
		switch {
		case strings.Contains(ext, "js") || strings.Contains(ext, "ts"):
			return fmt.Sprintf("await stripe.%s.create(params, { idempotencyKey: `%s-${order.id}` });", res, kind)
		case ext == ".py":
			return fmt.Sprintf("stripe.%s.create(**params, idempotency_key=f\"%s-{order.id}\")", map[string]string{"transfer": "Transfer", "payout": "Payout", "refund": "Refund", "charge": "PaymentIntent"}[kind], kind)
		case ext == ".rb":
			return fmt.Sprintf("Stripe::%s.create(params, { idempotency_key: \"%s-#{order.id}\" })", map[string]string{"transfer": "Transfer", "payout": "Payout", "refund": "Refund", "charge": "PaymentIntent"}[kind], kind)
		case ext == ".php":
			return fmt.Sprintf("$stripe->%s->create($params, ['idempotency_key' => \"%s-{$order->id}\"]);", res, kind)
		case ext == ".go":
			return fmt.Sprintf("params.SetIdempotencyKey(\"%s-\" + order.ID)", kind)
		}
	}
	if field == "idem" {
		return fmt.Sprintf(`"idem": "%s-" + order.id   // in the request body, the same for every attempt`, kind)
	}
	return fmt.Sprintf("%s: %s-<order id>   (a header, the same for every attempt)", field, kind)
}
