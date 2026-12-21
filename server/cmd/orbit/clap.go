package main

import (
	"fmt"
	"io"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
)

// The command line in the format of the clap 4 library that Orbit 0.5.1 used: the help texts, the usage errors and
// their exit codes stay the same for scripts. checkArgs runs before parseArgs, so parseArgs only ever sees a command
// line that clap accepts.

type option struct {
	long, value, help string // value "" is a switch
	required          bool
}

type command struct {
	name, about string
	options     []option // after the global options, in help order
	positional  string   // a required positional argument (backup verify/restore <ID>)
	subcommands []*command
	// runsAlone: the command runs without a subcommand too (push-relay, push-relay healthcheck).
	runsAlone bool
	hidden    bool
}

var globalOptions = []option{
	{long: "database", value: "DATABASE"},
	{long: "attachments", value: "ATTACHMENTS"},
	{long: "attachment-max-file-bytes", value: "ATTACHMENT_MAX_FILE_BYTES"},
	{long: "attachment-max-request-bytes", value: "ATTACHMENT_MAX_REQUEST_BYTES"},
	{long: "backups", value: "BACKUPS"},
}

func leaf(name, about string, options ...option) *command {
	return &command{name: name, about: about, options: options}
}

func group(name, about string, subcommands ...*command) *command {
	return &command{name: name, about: about, subcommands: subcommands}
}

var (
	origin = option{long: "origin", value: "ORIGIN"}
	email  = option{long: "email", value: "EMAIL", required: true}
	yes    = option{long: "yes"}
)

var rootCommand = &command{name: "orbit", about: "Orbit server and operations CLI", subcommands: []*command{
	leaf("serve", "", option{long: "listen", value: "LISTEN"}, origin),
	leaf("healthcheck", ""),
	group("config", "", leaf("check", ""), leaf("show", "")),
	group("migrate", "", leaf("status", ""),
		leaf("run", "", option{long: "reset"}, option{long: "seed"}, yes)),
	group("backup", "", leaf("create", ""), leaf("list", "", option{long: "pre-migration"}),
		&command{name: "verify", positional: "ID"},
		&command{name: "restore", positional: "ID", about: "Replaces the database and the attachments with a backup. " +
			"It first backs up the current data, so the restore can be undone",
			options: []option{{long: "no-safety-backup",
				help: "Skip the backup of the current data, for a database too damaged to back up"}}}),
	group("attachments", "Stored attachment files",
		leaf("compress", "Makes large images in the local attachment directory smaller: at most 2560 px, re-encoded "+
			"as WebP. Runs while Orbit is stopped; while it runs, use Admin → Storage → Compress images (also for S3 "+
			"files). The originals are replaced: make a backup first if you want to keep them",
			option{long: "dry-run", help: "Only reports what would change"}),
		leaf("forget-bucket", "Forgets the bucket that may still hold attachment files, so Orbit starts with "+
			"another bucket. Use it only when the files in that bucket are no longer needed, for example when the "+
			"bucket was deleted: Orbit does not read them again", yes)),
	leaf("db-reset", "", yes),
	leaf("seed", ""),
	leaf("db", "Opens an interactive SQL shell on the database: `psql` for Postgres, `sqlite3` for SQLite"),
	leaf("recovery-link", "", email, origin),
	group("root", "The root user: the account that manages Orbit and chooses the instance admins",
		leaf("show", "Prints the root user's email"),
		leaf("set", "Makes this account the root user and reinstates it if suspended. The previous root stays an "+
			"instance admin", email)),
	leaf("openapi", "", option{long: "output", value: "OUTPUT", required: true}),
	group("setup-token", "", leaf("init", "", origin), leaf("rotate", "", origin)),
	{name: "push-relay", about: "Runs the iOS push relay: it seals APNs device tokens and sends pushes to APNs " +
		"for Orbit servers. It reads only ORBIT_PUSH_RELAY_* and ORBIT_APNS_* and opens no database",
		runsAlone: true, subcommands: []*command{leaf("healthcheck", "Exits 0 when the local relay answers /healthz")}},
	{name: "version", hidden: true}, // Go only: prints the app version
}}

var helpCommand = &command{name: "help", about: "Print this message or the help of the given subcommand(s)"}

func (c *command) sub(name string) *command {
	for _, s := range c.subcommands {
		if s.name == name {
			return s
		}
	}
	return nil
}

// clapExit is what clap prints for a command line that it does not run: the text, where, and the exit code.
type clapExit struct {
	text   string
	stdout bool
	code   int
}

// checkArgs returns the clap exit for args, or nil when clap accepts them and the command runs.
func checkArgs(args []string) *clapExit {
	cmd, path := rootCommand, []string{"orbit"}
	used := map[string]bool{}
	seenOption := false
	hasPositional := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-h" || arg == "--help" {
			return &clapExit{text: help(cmd, path), stdout: true}
		}
		if strings.HasPrefix(arg, "--") && len(arg) > 2 {
			name, value, hasValue := strings.Cut(arg[2:], "=")
			opt, ok := findOption(cmd, name)
			if !ok {
				tip, similar := flagSuggestion(cmd, name)
				if similar != "" {
					used[similar] = true
				}
				return unexpected(cmd, path, used, arg, tip)
			}
			display := "--" + opt.long
			if opt.value != "" {
				display += " <" + opt.value + ">"
			}
			if used[opt.long] {
				return clapUsageError(cmd, path, nil, fmt.Sprintf("the argument '%s' cannot be used multiple times", display), "")
			}
			used[opt.long] = true
			seenOption = true
			if opt.value == "" {
				if hasValue {
					return clapUsageError(cmd, path, used,
						fmt.Sprintf("unexpected value '%s' for '--%s' found; no more were expected", value, opt.long), "")
				}
				continue
			}
			if !hasValue {
				if i+1 < len(args) && strings.HasPrefix(args[i+1], "-") && args[i+1] != "-" {
					// clap reads the next flag as a flag: an unknown one is the error.
					next, _, _ := strings.Cut(strings.TrimLeft(args[i+1], "-"), "=")
					if _, known := findOption(cmd, next); !known && next != "help" && args[i+1] != "-h" {
						return unexpected(cmd, path, nil, args[i+1], "")
					}
				}
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") && args[i+1] != "-" {
					return plainError(fmt.Sprintf("a value is required for '%s' but none was supplied", display))
				}
				i++
				value = args[i]
			}
			if problem := invalidValue(opt.long, value); problem != "" {
				return plainError(fmt.Sprintf("invalid value '%s' for '%s': %s", value, display, problem))
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			return unexpected(cmd, path, used, arg, "")
		}
		if len(cmd.subcommands) > 0 {
			if arg == "help" {
				return helpSubcommand(cmd, path, args[i+1:])
			}
			next := cmd.sub(arg)
			if next == nil {
				return unrecognized(cmd, path, arg)
			}
			cmd, path = next, append(path, arg)
			used, seenOption = map[string]bool{}, false
			continue
		}
		if cmd.positional != "" && !hasPositional {
			hasPositional = true
			continue
		}
		return unexpected(cmd, path, used, arg, "")
	}
	if len(cmd.subcommands) > 0 && !cmd.runsAlone {
		if !seenOption {
			return &clapExit{text: help(cmd, path), code: 2}
		}
		names := []string{}
		for _, s := range cmd.subcommands {
			if !s.hidden {
				names = append(names, s.name)
			}
		}
		names = append(names, "help")
		return clapUsageError(cmd, path, nil, fmt.Sprintf("'%s' requires a subcommand but one was not provided\n  "+
			"[subcommands: %s]", strings.Join(path, " "), strings.Join(names, ", ")), "")
	}
	var missing []string
	for _, opt := range cmd.options {
		if opt.required && !used[opt.long] {
			missing = append(missing, "--"+opt.long+" <"+opt.value+">")
		}
	}
	if cmd.positional != "" && !hasPositional {
		missing = append(missing, "<"+cmd.positional+">")
	}
	if len(missing) > 0 {
		return &clapExit{code: 2, text: "error: the following required arguments were not provided:\n  " +
			strings.Join(missing, "\n  ") + "\n\nUsage: " + smartUsage(cmd, path, used, true) +
			"\n\nFor more information, try '--help'.\n"}
	}
	return nil
}

func findOption(cmd *command, name string) (option, bool) {
	for _, list := range [][]option{globalOptions, cmd.options} {
		for _, opt := range list {
			if opt.long == name {
				return opt, true
			}
		}
	}
	return option{}, false
}

func invalidValue(long, value string) string {
	switch long {
	case "attachment-max-file-bytes", "attachment-max-request-bytes":
		if value == "" {
			return "cannot parse integer from empty string"
		}
		if _, err := strconv.ParseUint(strings.TrimPrefix(value, "+"), 10, 64); err != nil {
			if strings.Trim(strings.TrimPrefix(value, "+"), "0123456789") == "" && value != "+" {
				return "number too large to fit in target type"
			}
			return "invalid digit found in string"
		}
	case "listen":
		if _, err := netip.ParseAddrPort(value); err != nil {
			return "invalid socket address syntax"
		}
	}
	return ""
}

func plainError(message string) *clapExit {
	return &clapExit{code: 2, text: "error: " + message + "\n\nFor more information, try '--help'.\n"}
}

func clapUsageError(cmd *command, path []string, used map[string]bool, message, tip string) *clapExit {
	return &clapExit{code: 2, text: "error: " + message + "\n\n" + tip + "Usage: " + smartUsage(cmd, path, used, false) +
		"\n\nFor more information, try '--help'.\n"}
}

func unexpected(cmd *command, path []string, used map[string]bool, arg, tip string) *clapExit {
	if tip == "" && cmd.positional != "" && strings.HasPrefix(arg, "-") {
		tip = fmt.Sprintf("  tip: to pass '%s' as a value, use '-- %s'\n\n", arg, arg)
	}
	return clapUsageError(cmd, path, used, fmt.Sprintf("unexpected argument '%s' found", arg), tip)
}

func unrecognized(cmd *command, path []string, name string) *clapExit {
	var names []string
	for _, s := range cmd.subcommands {
		if !s.hidden {
			names = append(names, s.name)
		}
	}
	names = append(names, "help")
	tip := ""
	if similar := didYouMean(name, names); len(similar) == 1 {
		tip = fmt.Sprintf("  tip: a similar subcommand exists: '%s'\n\n", similar[0])
	} else if len(similar) > 1 {
		tip = fmt.Sprintf("  tip: some similar subcommands exist: '%s'\n\n", strings.Join(similar, "', '"))
	}
	return clapUsageError(cmd, path, nil, fmt.Sprintf("unrecognized subcommand '%s'", name), tip)
}

func flagSuggestion(cmd *command, name string) (string, string) {
	var longs []string
	for _, list := range [][]option{globalOptions, cmd.options} {
		for _, opt := range list {
			longs = append(longs, opt.long)
		}
	}
	longs = append(longs, "help")
	similar := didYouMean(name, longs)
	if len(similar) == 0 {
		return "", ""
	}
	best := similar[len(similar)-1]
	return fmt.Sprintf("  tip: a similar argument exists: '--%s'\n\n", best), best
}

// helpSubcommand is `orbit [path] help [names…]`.
func helpSubcommand(cmd *command, path []string, names []string) *clapExit {
	for _, name := range names {
		if name == "help" {
			return &clapExit{stdout: true, text: helpCommand.about + "\n\nUsage: " + strings.Join(append(path, "help"), " ") +
				" [COMMAND]...\n\nArguments:\n  [COMMAND]...  Print help for the subcommand(s)"}
		}
		next := cmd.sub(name)
		if next == nil || next.hidden {
			return clapUsageError(rootCommand, []string{"orbit"}, nil, fmt.Sprintf("unrecognized subcommand '%s'", name), "")
		}
		cmd, path = next, append(path, name)
	}
	return &clapExit{text: help(cmd, path), stdout: true}
}

// didYouMean gives clap's suggestions: the candidates whose Jaro similarity is above 0.7, the closest last.
func didYouMean(value string, candidates []string) []string {
	type scored struct {
		score float64
		name  string
	}
	var found []scored
	for _, c := range candidates {
		if s := jaro(value, c); s > 0.7 {
			found = append(found, scored{s, c})
		}
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].score < found[j].score })
	names := make([]string, len(found))
	for i, f := range found {
		names[i] = f.name
	}
	return names
}

// jaro is strsim::jaro.
func jaro(a, b string) float64 {
	ar, br := []rune(a), []rune(b)
	if len(ar) == 0 && len(br) == 0 {
		return 1
	}
	if len(ar) == 0 || len(br) == 0 {
		return 0
	}
	window := max(len(ar), len(br))/2 - 1
	if window < 0 {
		window = 0
	}
	aMatched, bMatched := make([]bool, len(ar)), make([]bool, len(br))
	matches := 0
	for i, r := range ar {
		lo, hi := max(0, i-window), min(len(br)-1, i+window)
		for j := lo; j <= hi; j++ {
			if !bMatched[j] && br[j] == r {
				aMatched[i], bMatched[j] = true, true
				matches++
				break
			}
		}
	}
	if matches == 0 {
		return 0
	}
	transpositions, j := 0, 0
	for i, r := range ar {
		if !aMatched[i] {
			continue
		}
		for !bMatched[j] {
			j++
		}
		if r != br[j] {
			transpositions++
		}
		j++
	}
	m := float64(matches)
	return (m/float64(len(ar)) + m/float64(len(br)) + (m-float64(transpositions/2))/m) / 3
}

// displayOptions are the options of the help, in clap's order: by declaration index, a global option before a
// local option of the same index.
func displayOptions(cmd *command) []option {
	var list []option
	for i := 0; i < max(len(globalOptions), len(cmd.options)); i++ {
		if i < len(globalOptions) {
			list = append(list, globalOptions[i])
		}
		if i < len(cmd.options) {
			list = append(list, cmd.options[i])
		}
	}
	return list
}

func spec(opt option) string {
	if opt.value == "" {
		return "--" + opt.long
	}
	return "--" + opt.long + " <" + opt.value + ">"
}

// helpUsage is the usage line of the help: `orbit path [OPTIONS] <required…> <COMMAND>`.
func helpUsage(cmd *command, path []string) string {
	usage := strings.Join(path, " ") + " [OPTIONS]"
	for _, opt := range cmd.options {
		if opt.required {
			usage += " " + spec(opt)
		}
	}
	if cmd.positional != "" {
		usage += " <" + cmd.positional + ">"
	}
	if len(cmd.subcommands) > 0 {
		usage += " " + commandSpec(cmd)
	}
	return usage
}

// smartUsage is the usage line of an error: the help usage when no argument was used, else the required and used
// arguments.
func smartUsage(cmd *command, path []string, used map[string]bool, smart bool) string {
	if !smart && len(used) == 0 {
		return helpUsage(cmd, path)
	}
	usage := strings.Join(path, " ")
	for _, opt := range displayOptions(cmd) {
		if opt.required || used[opt.long] {
			usage += " " + spec(opt)
		}
	}
	if cmd.positional != "" {
		usage += " <" + cmd.positional + ">"
	}
	if len(cmd.subcommands) > 0 {
		usage += " " + commandSpec(cmd)
	}
	return usage
}

func commandSpec(cmd *command) string {
	if cmd.runsAlone {
		return "[COMMAND]"
	}
	return "<COMMAND>"
}

const termWidth = 100

func help(cmd *command, path []string) string {
	var b strings.Builder
	if cmd.about != "" {
		b.WriteString(cmd.about + "\n\n")
	}
	b.WriteString("Usage: " + helpUsage(cmd, path) + "\n")
	if len(cmd.subcommands) > 0 {
		b.WriteString("\nCommands:\n")
		var rows [][2]string
		for _, s := range cmd.subcommands {
			if !s.hidden {
				rows = append(rows, [2]string{s.name, s.about})
			}
		}
		rows = append(rows, [2]string{helpCommand.name, helpCommand.about})
		writeRows(&b, "  ", rows, false)
	}
	if cmd.positional != "" {
		b.WriteString("\nArguments:\n")
		writeRows(&b, "  ", [][2]string{{"<" + cmd.positional + ">", ""}}, false)
	}
	b.WriteString("\nOptions:\n")
	var rows [][2]string
	for _, opt := range displayOptions(cmd) {
		rows = append(rows, [2]string{"    " + spec(opt), opt.help})
	}
	rows = append(rows, [2]string{"-h, --help", "Print help"})
	longest := 0
	for _, row := range rows {
		longest = max(longest, len(row[0]))
	}
	nextLine := false
	for _, row := range rows {
		taken := 2 + longest + 2
		if float64(taken)/termWidth > 0.40 && len([]rune(row[1])) > termWidth-taken {
			nextLine = true
		}
	}
	writeRows(&b, "  ", rows, nextLine)
	return strings.TrimSuffix(b.String(), "\n")
}

func writeRows(b *strings.Builder, indent string, rows [][2]string, nextLine bool) {
	longest := 0
	for _, row := range rows {
		longest = max(longest, len([]rune(row[0])))
	}
	for _, row := range rows {
		if nextLine {
			b.WriteString(indent + row[0] + "\n          " + row[1] + "\n")
			continue
		}
		b.WriteString(indent + row[0] + strings.Repeat(" ", longest-len([]rune(row[0]))) + "  " + row[1] + "\n")
	}
}

// printClapExit writes e like clap and returns its exit code.
func printClapExit(e *clapExit) int {
	var w io.Writer = os.Stderr
	if e.stdout {
		w = os.Stdout
	}
	text := e.text
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	fmt.Fprint(w, text)
	return e.code
}
