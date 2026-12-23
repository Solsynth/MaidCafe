package main

import (
	"fmt"
	"os"
	"strings"
)

// palette is a tiny ANSI formatter. Colour is enabled for interactive
// terminals unless NO_COLOR is set, or with CLICOLOR_FORCE=1; --json and
// --no-color always disable it so pipes and MaidKit get clean text.
type palette struct {
	enabled bool
}

func newPalette(noColor bool) palette {
	if noColor {
		return palette{}
	}
	if _, ok := os.LookupEnv("NO_COLOR"); ok {
		return palette{}
	}
	if os.Getenv("CLICOLOR_FORCE") != "" && os.Getenv("CLICOLOR_FORCE") != "0" {
		return palette{enabled: true}
	}
	info, err := os.Stdout.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return palette{}
	}
	return palette{enabled: true}
}

func (p palette) wrap(code, text string) string {
	if !p.enabled {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (p palette) bold(text string) string    { return p.wrap("1", text) }
func (p palette) dim(text string) string     { return p.wrap("2", text) }
func (p palette) cyan(text string) string    { return p.wrap("36", text) }
func (p palette) green(text string) string   { return p.wrap("32", text) }
func (p palette) yellow(text string) string  { return p.wrap("33", text) }
func (p palette) red(text string) string     { return p.wrap("31", text) }
func (p palette) magenta(text string) string { return p.wrap("35", text) }

func (p palette) heading(text string) string {
	return p.bold(p.cyan("▸ " + text))
}

func (p palette) field(label string, value string) string {
	return fmt.Sprintf("  %s  %s", p.dim(fmt.Sprintf("%-18s", label)), value)
}

func (p palette) ok(text string) string {
	return p.green("✔ " + text)
}

func (p palette) fail(text string) string {
	return p.red("✖ " + text)
}

func (p palette) warn(text string) string {
	return p.yellow("! " + text)
}

func secretState(value string) string {
	if strings.TrimSpace(value) == "" {
		return "not set"
	}
	return "set"
}
