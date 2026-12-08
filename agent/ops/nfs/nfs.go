// SPDX-License-Identifier: AGPL-3.0-only

// Package nfs implements the "nfs" family: reading the exports files and generating the anaNAS one.
package nfs

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"sort"
	"strconv"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

const maxExportsFile = 1 << 20

// Deps are the dependencies of the family.
type Deps struct {
	Sys   sysexec.System
	Pools *validate.Pools
}

// Ops returns the operations of the family.
func Ops(d Deps) []registry.Op {
	return []registry.Op{
		{Name: "nfs.exports.read", Handler: d.exportsRead},
		{Name: "nfs.exports.apply", Handler: d.exportsApply},
	}
}

// Client is one client specification of an export, with its options.
type Client struct {
	Client  string   `json:"client"`
	Options []string `json:"options"`
}

// Export is one line of an exports file.
type Export struct {
	Path           string   `json:"path"`
	Source         string   `json:"source"`
	Line           int      `json:"line"`
	DefaultOptions []string `json:"default_options"`
	Clients        []Client `json:"clients"`
}

// Exports is the result of nfs.exports.read.
type Exports struct {
	Installed bool     `json:"installed"`
	Exports   []Export `json:"exports"`
}

func (d Deps) exportsRead(_ context.Context, _ json.RawMessage) (any, error) {
	res := Exports{Exports: []Export{}}
	main, err := sysexec.ReadFile(d.Sys.Files, "etc/exports", maxExportsFile)
	switch {
	case err == nil:
		res.Installed = true
		res.Exports = append(res.Exports, Parse(string(main), "/etc/exports")...)
	case errors.Is(err, fs.ErrNotExist):
		// NFS server not installed; exports.d may still exist (ZFS sharenfs writes there).
	default:
		return nil, apierr.New(apierr.Internal, "cannot read /etc/exports")
	}

	extra, _ := fs.Glob(d.Sys.Files, "etc/exports.d/*.exports")
	sort.Strings(extra)
	for _, name := range extra {
		data, err := sysexec.ReadFile(d.Sys.Files, name, maxExportsFile)
		if err != nil {
			return nil, apierr.New(apierr.Internal, "cannot read /%s", name)
		}
		res.Exports = append(res.Exports, Parse(string(data), "/"+name)...)
	}
	return res, nil
}

// Parse reads an exports(5) file. Lines it cannot understand are skipped: this is a report of what exists,
// not a validator.
func Parse(content, source string) []Export {
	var out []Export
	lines := strings.Split(strings.ReplaceAll(content, "\r", ""), "\n")
	for i := 0; i < len(lines); i++ {
		start := i + 1
		line := lines[i]
		// A trailing backslash continues the entry on the next line.
		for strings.HasSuffix(line, "\\") && i+1 < len(lines) {
			i++
			line = strings.TrimSuffix(line, "\\") + " " + lines[i]
		}
		tokens := tokenize(line)
		if len(tokens) == 0 {
			continue
		}
		e := Export{
			Path: unescape(tokens[0]), Source: source, Line: start,
			DefaultOptions: []string{}, Clients: []Client{},
		}
		if !strings.HasPrefix(e.Path, "/") {
			continue
		}
		for _, tok := range tokens[1:] {
			if strings.HasPrefix(tok, "-") {
				e.DefaultOptions = append(e.DefaultOptions, splitOptions(tok[1:])...)
				continue
			}
			client, opts := tok, ""
			if open := strings.IndexByte(tok, '('); open >= 0 && strings.HasSuffix(tok, ")") {
				client, opts = tok[:open], tok[open+1:len(tok)-1]
			}
			if client == "" {
				client = "*" // "(rw)" with no host applies to everyone
			}
			e.Clients = append(e.Clients, Client{Client: client, Options: splitOptions(opts)})
		}
		out = append(out, e)
	}
	return out
}

// tokenize splits on white space outside double quotes and parentheses, and stops at an unquoted '#'.
func tokenize(line string) []string {
	var tokens []string
	var cur strings.Builder
	inQuote, depth, has := false, 0, false
	flush := func() {
		if has {
			tokens = append(tokens, cur.String())
			cur.Reset()
			has = false
		}
	}
	for _, r := range line {
		switch {
		case r == '"':
			inQuote = !inQuote
			has = true
		case inQuote:
			cur.WriteRune(r)
		case r == '#' && depth == 0:
			flush()
			return tokens
		case (r == ' ' || r == '\t') && depth == 0:
			flush()
		default:
			if r == '(' {
				depth++
			} else if r == ')' && depth > 0 {
				depth--
			}
			cur.WriteRune(r)
			has = true
		}
	}
	flush()
	return tokens
}

func splitOptions(s string) []string {
	out := []string{}
	for _, o := range strings.Split(s, ",") {
		if o = strings.TrimSpace(o); o != "" {
			out = append(out, o)
		}
	}
	return out
}

// unescape decodes the \ooo octal escapes exports(5) uses for spaces and other characters in a path.
func unescape(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
