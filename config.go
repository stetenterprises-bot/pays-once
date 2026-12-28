package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/stetenterprises-bot/pays-once/sim"
)

type HTTPTrigger struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Body    json.RawMessage   `json:"body"`
}

type HookTrigger struct {
	Provider string         `json:"provider"`
	URL      string         `json:"url"`
	Secret   string         `json:"secret"`
	Event    map[string]any `json:"event"`
}

type MCPTrigger struct {
	Command   string         `json:"command"`
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
}

type Trigger struct {
	Command string       `json:"command,omitempty"`
	HTTP    *HTTPTrigger `json:"http,omitempty"`
	Webhook *HookTrigger `json:"webhook,omitempty"`
	MCP     *MCPTrigger  `json:"mcp,omitempty"`
	Repeat  string       `json:"repeat,omitempty"`
}

type HookTarget struct {
	Provider string `json:"provider"`
	URL      string `json:"url"`
	Secret   string `json:"secret"`
}

type Config struct {
	Name     string                       `json:"name,omitempty"`
	Setup    []string                     `json:"setup,omitempty"`
	Start    string                       `json:"start,omitempty"`
	Ready    string                       `json:"ready,omitempty"`
	Trigger  Trigger                      `json:"trigger"`
	Tick     string                       `json:"tick,omitempty"`
	Env      map[string]string            `json:"env,omitempty"`
	Services []string                     `json:"services,omitempty"`
	Prepare  string                       `json:"prepare,omitempty"`
	SaysPaid string                       `json:"says_paid,omitempty"`
	SettleMS int                          `json:"settle_ms,omitempty"`
	Webhooks []HookTarget                 `json:"webhooks,omitempty"`  // where the stand-ins send their own webhooks
	Hosts    map[string]string            `json:"hosts,omitempty"`     // other names for a provider, for example {"pay.internal": "stripe"}
	StandIns []*sim.Custom                `json:"stand_ins,omitempty"` // providers this tool does not know, described by the project
	Seed     map[string][]json.RawMessage `json:"seed,omitempty"`      // objects that exist at the provider before the test
}

const configName = "pays-once.json"

var lineComment = regexp.MustCompile(`(?m)^\s*//.*$`)

func readConfig(dir string) (*Config, error) { return readConfigFile(dir, configName) }

func readConfigFile(dir, name string) (*Config, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(strings.NewReader(lineComment.ReplaceAllString(string(b), "")))
	d.DisallowUnknownFields()
	var c Config
	if err := d.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &c, c.check(dir)
}

func (c *Config) check(dir string) error {
	n := 0
	for _, x := range []bool{c.Trigger.Command != "", c.Trigger.HTTP != nil, c.Trigger.Webhook != nil, c.Trigger.MCP != nil} {
		if x {
			n++
		}
	}
	if n != 1 {
		return errors.New(configName + `: "trigger" needs exactly one of command, http, webhook or mcp`)
	}
	if (c.Trigger.HTTP != nil || c.Trigger.Webhook != nil) && c.Start == "" {
		return errors.New(configName + `: "start" is needed when the trigger is http or webhook`)
	}
	switch c.Trigger.Repeat {
	case "":
		c.Trigger.Repeat = "caller"
		if c.Trigger.Webhook != nil {
			c.Trigger.Repeat = "always"
		}
	case "always", "caller", "never":
	default:
		return errors.New(configName + `: "repeat" is always, caller or never`)
	}
	for _, s := range c.Services {
		if s != "postgres" && s != "redis" && s != "mysql" {
			return fmt.Errorf(`%s: service %q is not available; use postgres, mysql or redis`, configName, s)
		}
	}
	for _, x := range c.StandIns {
		if err := x.Check(); err != nil {
			return fmt.Errorf("%s: %w", configName, err)
		}
	}
	sim.Use(c.StandIns)
	for h, p := range c.Hosts {
		if sim.Named(p) == nil {
			return fmt.Errorf("%s: \"hosts\": there is no stand-in called %q (for %s)", configName, p, h)
		}
	}
	if c.SettleMS <= 0 {
		c.SettleMS = 800
	}
	if c.Name == "" {
		c.Name = filepath.Base(dir)
	}
	return nil
}
