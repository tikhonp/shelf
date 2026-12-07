package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/tikhonp/shelf/internal/modules/agents"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform"
	"golang.org/x/term"
)

type agentsCommand struct {
	action, name string
	id           int64
	ops          []string
}

func parseAgents(args []string) (agentsCommand, error) {
	bad := func() (agentsCommand, error) {
		return agentsCommand{}, errors.New("use manage agents add <name> [--ops op1,op2], list, revoke <id>, or secret <id>")
	}
	if len(args) == 0 {
		return bad()
	}
	c := agentsCommand{action: args[0]}
	switch c.action {
	case "list":
		if len(args) != 1 {
			return bad()
		}
	case "revoke", "secret":
		if len(args) != 2 {
			return bad()
		}
		var err error
		if c.id, err = strconv.ParseInt(args[1], 10, 64); err != nil || c.id <= 0 {
			return bad()
		}
	case "add":
		if len(args) != 2 && len(args) != 4 {
			return bad()
		}
		c.name = args[1]
		if len(args) == 4 {
			if args[2] != "--ops" || args[3] == "" {
				return bad()
			}
			c.ops = strings.Split(args[3], ",")
		}
	default:
		return bad()
	}
	return c, nil
}

func (c cli) agents(ctx context.Context, app *platform.App, cmd agentsCommand) error {
	mod, ok := app.Module(agents.Name)
	if !ok {
		return errors.New("agents module is not registered")
	}
	m, ok := mod.(*agents.Module)
	if !ok {
		return errors.New("invalid agents module")
	}
	switch cmd.action {
	case "add":
		conn, token, err := m.AddConnection(ctx, cmd.name, cmd.ops)
		if err != nil {
			return err
		}
		c.printSecret(m, conn, token)
	case "secret":
		conn, token, err := m.NewSecret(ctx, cmd.id)
		if err != nil {
			return err
		}
		sayf(c.stdout, "The old secret no longer works.\n")
		c.printSecret(m, conn, token)
	case "revoke":
		if err := m.RevokeConnection(ctx, cmd.id); err != nil {
			return err
		}
		sayf(c.stdout, "Revoked connection %d\n", cmd.id)
	case "list":
		cs, err := m.ListConnections(ctx)
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
		sayln(w, "ID\tNAME\tOPERATIONS\tCREATED\tLAST USED\tREVOKED")
		for _, conn := range cs {
			last, revoked := "", ""
			if conn.LastUsedAt != nil {
				last = *conn.LastUsedAt
			}
			if conn.RevokedAt != nil {
				revoked = *conn.RevokedAt
			}
			sayf(w, "%d\t%s\t%s\t%s\t%s\t%s\n", conn.ID, conn.Name, strings.Join(conn.Operations, ","), conn.CreatedAt, last, revoked)
		}
		return w.Flush()
	}
	return nil
}

func (c cli) printSecret(m *agents.Module, conn agents.Connection, token string) {
	sayf(c.stdout, "Connection %d: %s\nSHELF_AGENT_TOKEN=%s\nStore this secret now. Shelf will not show it again.\n", conn.ID, conn.Name, token)
	if text, ok := m.Prompt(token); ok {
		sayf(c.stdout, "\nThis prompt holds the secret. Paste it only into the agent.\n\n%s\n", text)
	} else {
		sayf(c.stdout, "Set SHELF_PUBLIC_URL to get a prompt with the secret, or copy the setup prompt from Status and give the agent SHELF_AGENT_TOKEN.\n")
	}
}

const (
	passwordStdinFlag = "--password-stdin"
	maxStdinPassword  = 4096
	maxShown          = 120
)

func terminalPassword(prompt string) (string, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", errors.New("password entry needs a terminal; use docker exec -it, or pipe it in with --password-stdin")
	}
	_, _ = fmt.Fprint(os.Stderr, prompt)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	_, _ = fmt.Fprintln(os.Stderr)
	return string(b), err
}

func stdinPassword(r io.Reader) (string, error) {
	if r == nil {
		return "", errors.New("no standard input")
	}
	b, err := io.ReadAll(io.LimitReader(r, maxStdinPassword+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxStdinPassword {
		return "", errors.New("standard input is too long for a password")
	}
	b = bytes.TrimSuffix(bytes.TrimSuffix(b, []byte("\n")), []byte("\r"))
	if len(b) == 0 {
		return "", errors.New("no password on standard input")
	}
	if bytes.ContainsAny(b, "\r\n") {
		return "", errors.New("standard input has more than one line; pipe only the password")
	}
	return string(b), nil
}

func usersArgs(args []string) (rest []string, fromStdin bool) {
	for _, a := range args {
		if a == passwordStdinFlag && !fromStdin {
			fromStdin = true
			continue
		}
		rest = append(rest, a)
	}
	return rest, fromStdin
}

func (c cli) users(ctx context.Context, app *platform.App, args []string) error {
	if err := app.Auth.Ready(ctx); err != nil {
		return err
	}
	args, fromStdin := usersArgs(args)
	switch args[0] {
	case "list":
		rows, err := app.Auth.List(ctx)
		if err != nil {
			return err
		}
		for _, a := range rows {
			sayf(c.stdout, "%d\t%s\t%s\n", a.ID, a.Username, a.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"))
		}
		return nil
	case "delete":
		return app.Auth.Delete(ctx, args[1])
	case "reset-passkeys":
		return app.Auth.Reset(ctx, args[1], "", true)
	case "add", "set-password":
		password, err := c.newPassword(fromStdin)
		if err != nil {
			return err
		}
		if args[0] == "add" {
			return app.Auth.Add(ctx, args[1], password)
		}
		return app.Auth.Reset(ctx, args[1], password, false)
	}
	return errors.New("unknown users command")
}

func (c cli) newPassword(fromStdin bool) (string, error) {
	if fromStdin {
		return stdinPassword(c.stdin)
	}
	read := c.passwordReader
	if read == nil {
		read = terminalPassword
	}
	password, err := read("Password: ")
	if err != nil {
		return "", err
	}
	confirm, err := read("Confirm password: ")
	if err != nil {
		return "", err
	}
	if password != confirm {
		return "", errors.New("passwords do not match")
	}
	return password, nil
}

func validUsersArgs(args []string) bool {
	args, fromStdin := usersArgs(args)
	if fromStdin && (len(args) != 2 || (args[0] != "add" && args[0] != "set-password")) {
		return false
	}
	if len(args) == 1 && args[0] == "list" {
		return true
	}
	if len(args) != 2 {
		return false
	}
	switch args[0] {
	case "add", "delete", "set-password", "reset-passkeys":
		return true
	}
	return false
}

func printTags(w io.Writer, path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	f, err := tagio.Read(path)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	sayf(tw, "File\t%s\n", f.Path)
	sayf(tw, "Format\t%s\n", describe(f))
	sayf(tw, "Size\t%d bytes, modified %s\n", f.Size, f.ModTime.UTC().Format(time.RFC3339))
	sayf(tw, "Revision\t%s\n", f.Revision())
	if len(f.Pictures) == 0 {
		sayln(tw, "Pictures\tnone")
	}
	for i, p := range f.Pictures {
		label := ""
		if i == 0 {
			label = "Pictures"
		}
		var parts []string
		for _, s := range []string{p.Type, p.MIME, p.Description} {
			if s != "" {
				parts = append(parts, s)
			}
		}
		sayf(tw, "%s\t%d: %s\n", label, i+1, strings.Join(parts, ", "))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	standard, extended := f.Groups()
	sayf(w, "\nStandard: %s Navidrome reads\n", keys(len(standard)))
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, k := range standard {
		var names []string
		for _, fd := range tagio.FieldsOf(f.Format, k) {
			names = append(names, fd.Name)
		}
		field := strings.Join(names, ", ")
		if f.Format.ReadOnly(k) {
			field += " (read-only)"
		}
		printValues(tw, []string{k, field}, f.Tags[k])
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	sayf(w, "\nExtended: %s Navidrome never reads\n", keys(len(extended)))
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, k := range extended {
		printValues(tw, []string{k}, f.Tags[k])
	}
	return tw.Flush()
}

func keys(n int) string {
	if n == 1 {
		return "1 key"
	}
	return strconv.Itoa(n) + " keys"
}

func printValues(w io.Writer, cells, vs []string) {
	for i, v := range vs {
		row := cells
		if i > 0 {
			row = make([]string, len(cells))
		}
		sayf(w, "  %s\t%s\n", strings.Join(row, "\t"), shorten(v))
	}
}

func shorten(v string) string {
	v = strings.ReplaceAll(v, "\r\n", "\n")
	n := len([]rune(v))
	v = strings.ReplaceAll(v, "\n", `\n`)
	if r := []rune(v); len(r) > maxShown {
		return string(r[:maxShown]) + "… (" + strconv.Itoa(n) + " characters)"
	}
	return v
}

func describe(f tagio.File) string {
	a := f.Audio
	label := f.Format.Label
	if a.Codec != "" {
		label += " (" + a.Codec + ")"
	}
	q := ""
	if a.BitDepth > 0 {
		q = fmt.Sprintf("%d-bit ", a.BitDepth)
	}
	q += strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.1f", float64(a.SampleRate)/1000), "0"), ".") + " kHz"
	if a.BitDepth == 0 && a.BitRate > 0 {
		q += fmt.Sprintf(" %d kbit/s", a.BitRate)
	}
	secs := int(a.Length.Round(time.Second) / time.Second)
	return fmt.Sprintf("%s %s, %d channels, %d:%02d", label, q, a.Channels, secs/60, secs%60)
}
