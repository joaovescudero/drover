package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/joaovescudero/drover/internal/client"
)

type settingsEditor[I, S any] struct {
	kind  string
	yaml  string
	path  string
	find  func() (*I, error)
	get   func(*I) S
	set   func(s *S, it *I, key, value string) error
	print func(*I)
}

func (e settingsEditor[I, S]) run(ctx context.Context, c *client.Client, args []string) error {
	fs := flag.NewFlagSet(e.kind, flag.ExitOnError)
	reset := fs.Bool("reset", false, "drop every override (back to "+e.yaml+")")
	asJSON := fs.Bool("json", false, "print the settings as JSON")
	apply := fs.String("apply", "", "replace the settings with this JSON file (- = stdin)")
	var sets multiFlag
	fs.Var(&sets, "set", "override key=value (repeatable)")
	fs.Parse(args)
	it, err := e.find()
	if err != nil {
		return err
	}
	switch {
	case *reset:
		if _, err := c.Do(ctx, "DELETE", e.path, nil, nil); err != nil {
			return err
		}
	case *apply != "":
		var b []byte
		if *apply == "-" {
			b, err = io.ReadAll(os.Stdin)
		} else {
			b, err = os.ReadFile(*apply)
		}
		if err != nil {
			return err
		}
		var s S
		if err := json.Unmarshal(b, &s); err != nil {
			return fmt.Errorf("%s: %w", *apply, err)
		}
		if _, err := c.Do(ctx, "PUT", e.path, s, nil); err != nil {
			return err
		}
	case len(sets) > 0:
		s := e.get(it)
		for _, kv := range sets {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return fmt.Errorf("--set expects key=value, got %q", kv)
			}
			if err := e.set(&s, it, strings.TrimSpace(k), strings.TrimSpace(v)); err != nil {
				return err
			}
		}
		if _, err := c.Do(ctx, "PUT", e.path, s, nil); err != nil {
			return err
		}
	}
	if it, err = e.find(); err != nil {
		return err
	}
	if *asJSON {
		b, _ := json.MarshalIndent(e.get(it), "", "  ")
		fmt.Println(string(b))
		return nil
	}
	e.print(it)
	return nil
}

func findByID[I any](ctx context.Context, c *client.Client, path, kind, id string, idOf func(I) string) func() (*I, error) {
	return func() (*I, error) {
		var list []I
		if _, err := c.Do(ctx, "GET", path, nil, &list); err != nil {
			return nil, err
		}
		for i := range list {
			if idOf(list[i]) == id {
				return &list[i], nil
			}
		}
		return nil, fmt.Errorf("unknown %s %s", kind, id)
	}
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }
