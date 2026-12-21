package hcproxy

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"devsandbox/internal/termsafe"
)

// maxArgBytes bounds one argument a launch supplies for a placeholder.
const maxArgBytes = 4096

var placeholderRe = regexp.MustCompile(`^<[A-Za-z0-9_-]+>$`)

// Command is one launch the user permitted: a program and the exact shape of
// its arguments. A launch must match it word for word, so the sandbox chooses
// the value of each placeholder and nothing else - not the number of
// arguments, not their order, not a fixed word.
type Command struct {
	// Program is argv[0], matched byte for byte.
	Program string

	words []commandWord
}

type commandWord struct {
	literal     string
	placeholder bool
}

// ParseCommand reads a [tools.hc] commands entry: words separated by
// whitespace, the first one the program. A later word written <name> stands
// for exactly one argument of the launch's choosing; any other word must
// appear in the launch as written.
//
// There is no quoting, so a word cannot hold whitespace. A word that carries
// an angle bracket without being a whole placeholder is refused rather than
// read as a literal: `<a b>` or `--file=<path>` is a pattern the user
// believes in and this parser does not implement.
func ParseCommand(entry string) (Command, error) {
	fields := strings.Fields(entry)
	if len(fields) == 0 {
		return Command{}, fmt.Errorf("it is empty")
	}
	cmd := Command{Program: fields[0]}
	if strings.ContainsAny(cmd.Program, "<>") {
		return Command{}, fmt.Errorf("the program cannot be a placeholder")
	}
	for _, field := range fields[1:] {
		switch {
		case placeholderRe.MatchString(field):
			cmd.words = append(cmd.words, commandWord{placeholder: true})
		case strings.ContainsAny(field, "<>"):
			return Command{}, fmt.Errorf("%q is not a whole <name> placeholder", field)
		default:
			cmd.words = append(cmd.words, commandWord{literal: field})
		}
	}
	return cmd, nil
}

// Match reports whether argv is this command with every placeholder filled.
//
// herdr-core executes the argv as given, with no shell, so a placeholder
// value cannot become a second command. What is refused in one is what would
// act on the terminal the user looks at.
func (c Command) Match(argv []string) bool {
	if len(argv) != len(c.words)+1 || argv[0] != c.Program {
		return false
	}
	for i, word := range c.words {
		arg := argv[i+1]
		if !word.placeholder {
			if arg != word.literal {
				return false
			}
			continue
		}
		if len(arg) > maxArgBytes || !utf8.ValidString(arg) || termsafe.HasControlRune(arg) {
			return false
		}
	}
	return true
}

func matchAny(commands []Command, argv []string) bool {
	for _, c := range commands {
		if c.Match(argv) {
			return true
		}
	}
	return false
}
