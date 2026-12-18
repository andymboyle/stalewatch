// colour.go holds the terminal colour helpers shared by the human-readable
// renderers (report, doctor, leak) and the Claude Code status line.
//
// Only the basic ANSI colours (31 red, 32 green, 33 yellow) and dim (2) are
// used, so the output follows the user's terminal theme. Every helper takes an
// explicit enabled flag and returns s unchanged when it is false; callers decide
// once per command (ColorEnabled) and pass the flag down. Colour wraps text
// that is already padded, so %-Ns alignment is computed on the plain text.
package format

import "regexp"

// ANSI SGR sequences. Reset is the full reset (0), which the status line has
// always emitted.
const (
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiDim    = "\x1b[2m"
	ansiReset  = "\x1b[0m"
)

// Red wraps s in red when enabled (failures, confirmed deaf, true alerts).
func Red(enabled bool, s string) string { return wrap(enabled, ansiRed, s) }

// Green wraps s in green when enabled (ok, pass, alive).
func Green(enabled bool, s string) string { return wrap(enabled, ansiGreen, s) }

// Yellow wraps s in yellow when enabled (warnings, expected deaf, restarts).
func Yellow(enabled bool, s string) string { return wrap(enabled, ansiYellow, s) }

// Dim wraps s in the dim attribute when enabled (field names, no-evidence labels).
func Dim(enabled bool, s string) string { return wrap(enabled, ansiDim, s) }

func wrap(enabled bool, code, s string) string {
	if !enabled || s == "" {
		return s
	}
	return code + s + ansiReset
}

// ansiPattern matches the SGR sequences this package emits (and any other
// "ESC [ digits/semicolons m" sequence).
var ansiPattern = regexp.MustCompile("\x1b\\[[0-9;]*m")

// StripANSI removes SGR colour sequences; tests use it to check that coloured
// output has the same text and alignment as plain output.
func StripANSI(s string) string { return ansiPattern.ReplaceAllString(s, "") }

// ColorEnabled decides whether human-readable output gets colour. Rules, first
// match wins:
//
//	NO_COLOR set (any value, even empty)   off  (https://no-color.org)
//	CLICOLOR_FORCE set and not "0"         on   (screenshots, tests, pagers with -R)
//	TERM=dumb                              off
//	otherwise                              on only when the output is a terminal
//
// lookup is os.LookupEnv in production; isTerminal is whether the output
// stream is a terminal. --json, hook and piped output never call this with
// colour in mind: JSON renderers take no colour flag, and a pipe is not a
// terminal.
func ColorEnabled(isTerminal bool, lookup func(string) (string, bool)) bool {
	if _, set := lookup("NO_COLOR"); set {
		return false
	}
	if v, set := lookup("CLICOLOR_FORCE"); set && v != "" && v != "0" {
		return true
	}
	if v, _ := lookup("TERM"); v == "dumb" {
		return false
	}
	return isTerminal
}
