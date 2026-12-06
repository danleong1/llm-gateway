// Command gwctl holds small admin helpers and a client for the admin API.
//
//	gwctl genkey                      print a new API key and the hash to put in config
//	gwctl hash <key>                  print the hash of an existing key
//	gwctl team create <id> [flags]    create a team
//	gwctl team list                   list teams
//	gwctl key create <team> [flags]   create a key; prints the plaintext key once
//	gwctl key revoke <key-id>         revoke a key
//	gwctl usage <team> [flags]        usage totals by model or day
//
// Admin API commands take -url (default $GATEWAY_URL, else
// http://localhost:8080) and -token (default $GATEWAY_ADMIN_TOKEN).
package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/danleong1/llm-gateway/internal/auth"
)

const usageText = `usage:
  gwctl genkey
  gwctl hash <key>
  gwctl team create <id> [-name NAME] [-rpm N] [-tpm N] [-budget-usd 12.50] [-soft-limit-pct N]
  gwctl team list
  gwctl key create <team> [-name NAME] [-rpm N] [-tpm N] [-models smart,fast]
  gwctl key revoke <key-id>
  gwctl usage <team> [-from 2026-12-01] [-to 2027-01-01] [-group-by model|day]
admin commands also take -url and -token (default $GATEWAY_URL, $GATEWAY_ADMIN_TOKEN)`

var errUsage = errors.New(usageText)

func main() {
	err := run(os.Args[1:], os.Getenv, os.Stdout)
	if errors.Is(err, errUsage) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gwctl:", err)
		os.Exit(1)
	}
}

func run(args []string, getenv func(string) string, stdout io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}
	switch cmd, rest := args[0], args[1:]; cmd {
	case "genkey":
		key, hash, err := auth.GenerateKey()
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "key:  %s   (give this to the client; it is not stored)\nhash: %s   (put this in config)\n", key, hash)
		return err
	case "hash":
		if len(rest) != 1 {
			return errUsage
		}
		_, err := fmt.Fprintln(stdout, auth.HashKey(rest[0]))
		return err
	case "team", "key":
		if len(rest) == 0 {
			return errUsage
		}
		return runAdmin(cmd+" "+rest[0], rest[1:], getenv, stdout)
	case "usage":
		return runAdmin(cmd, rest, getenv, stdout)
	default:
		return errUsage
	}
}

// runAdmin parses one admin API command and sends it.
func runAdmin(cmd string, args []string, getenv func(string) string, stdout io.Writer) error {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	baseURL := fs.String("url", cmp.Or(getenv("GATEWAY_URL"), "http://localhost:8080"), "gateway base URL")
	token := fs.String("token", getenv("GATEWAY_ADMIN_TOKEN"), "admin token")
	name := fs.String("name", "", "team or key name")
	rpm := fs.Int("rpm", 0, "requests per minute; 0 = unlimited")
	tpm := fs.Int("tpm", 0, "tokens per minute; 0 = unlimited")
	budgetUSD := fs.String("budget-usd", "0", "monthly budget in USD; 0 = unlimited")
	softLimitPct := fs.Int("soft-limit-pct", 0, "warn once this share of the budget is used")
	models := fs.String("models", "", "comma-separated model allowlist; empty = all")
	from := fs.String("from", "", "start, RFC 3339 or YYYY-MM-DD (default: start of this month)")
	to := fs.String("to", "", "end, exclusive (default: now)")
	groupBy := fs.String("group-by", "model", "model or day")
	positional, err := parseInterleaved(fs, args)
	if err != nil {
		return fmt.Errorf("%w\n\n%s", err, usageText)
	}
	if *token == "" {
		return errors.New("no admin token: set -token or GATEWAY_ADMIN_TOKEN")
	}
	c := client{baseURL: strings.TrimRight(*baseURL, "/"), token: *token, http: &http.Client{Timeout: 30 * time.Second}}

	switch {
	case cmd == "team create" && len(positional) == 1:
		budget, err := parseUSDMicros(*budgetUSD)
		if err != nil {
			return fmt.Errorf("-budget-usd: %w", err)
		}
		return c.do(stdout, "POST", "/admin/teams", map[string]any{
			"id": positional[0], "name": *name, "rpm": *rpm, "tpm": *tpm,
			"monthly_budget_micros": budget, "soft_limit_pct": *softLimitPct,
		})
	case cmd == "team list" && len(positional) == 0:
		return c.do(stdout, "GET", "/admin/teams", nil)
	case cmd == "key create" && len(positional) == 1:
		body := map[string]any{"name": *name, "rpm": *rpm, "tpm": *tpm}
		if *models != "" {
			body["models"] = strings.Split(*models, ",")
		}
		return c.do(stdout, "POST", "/admin/teams/"+url.PathEscape(positional[0])+"/keys", body)
	case cmd == "key revoke" && len(positional) == 1:
		return c.do(stdout, "DELETE", "/admin/keys/"+url.PathEscape(positional[0]), nil)
	case cmd == "usage" && len(positional) == 1:
		q := url.Values{"group_by": {*groupBy}}
		if *from != "" {
			q.Set("from", *from)
		}
		if *to != "" {
			q.Set("to", *to)
		}
		return c.do(stdout, "GET", "/admin/teams/"+url.PathEscape(positional[0])+"/usage?"+q.Encode(), nil)
	}
	return errUsage
}

// parseInterleaved parses flags that may come before or after positional
// arguments, which the flag package alone stops at.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// parseUSDMicros converts a decimal dollar amount to micro-dollars exactly,
// without passing through a float.
func parseUSDMicros(s string) (int64, error) {
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" || len(frac) > 6 || strings.HasPrefix(whole, "-") || strings.HasPrefix(whole, "+") {
		return 0, fmt.Errorf("%q is not a dollar amount with at most 6 decimals", s)
	}
	dollars, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a dollar amount with at most 6 decimals", s)
	}
	var micros int64
	if frac != "" {
		micros, err = strconv.ParseInt(frac+strings.Repeat("0", 6-len(frac)), 10, 64)
		if err != nil || strings.HasPrefix(frac, "-") || strings.HasPrefix(frac, "+") {
			return 0, fmt.Errorf("%q is not a dollar amount with at most 6 decimals", s)
		}
	}
	if dollars > (1<<63-1-micros)/1_000_000 {
		return 0, fmt.Errorf("%q is too large", s)
	}
	return dollars*1_000_000 + micros, nil
}

type client struct {
	baseURL, token string
	http           *http.Client
}

// do sends one admin request and prints the JSON response, indented. A
// non-2xx response is an error carrying the API's message.
func (c client) do(stdout io.Writer, method, path string, body any) error {
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.baseURL+path, reqBody)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct{ Type, Message string } `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error.Message != "" {
			return fmt.Errorf("%s %s: %d %s: %s", method, path, resp.StatusCode, e.Error.Type, e.Error.Message)
		}
		return fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out bytes.Buffer
	if err := json.Indent(&out, raw, "", "  "); err != nil {
		_, err = stdout.Write(raw)
		return err
	}
	_, err = fmt.Fprintln(stdout, strings.TrimSpace(out.String()))
	return err
}
