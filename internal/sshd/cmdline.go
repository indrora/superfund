package sshd

import (
	"errors"
	"strings"
)

// splitCommand splits an SSH command line the way a POSIX shell would split
// simple words, and refuses anything a shell would treat as more than that.
//
// Supported: whitespace separation, '...' (literal), "..." (with \" \\ \$ \`
// escapes), and backslash escapes outside quotes. git itself sends commands
// like this one, where the repo name contains a single quote:
//
//	git-upload-pack '/repo/it'\''s.git'
//
// Refused: unbalanced quotes and unquoted shell metacharacters
// (; & | < > ( ) $ ` and newlines). Nothing is ever run through a shell, but
// a command that only makes sense to a shell is not one we understand.
func splitCommand(s string) ([]string, error) {
	var (
		args    []string
		cur     strings.Builder
		inWord  bool
		inS     bool // inside '...'
		inD     bool // inside "..."
		escaped bool
		escD    bool // the pending escape started inside "..."
	)
	flush := func() {
		if inWord {
			args = append(args, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	for _, r := range s {
		switch {
		case escaped:
			// Inside "...", a backslash only escapes " \ $ and `; before
			// anything else it is kept, as in sh.
			if escD && !strings.ContainsRune("\"\\$`", r) {
				cur.WriteRune('\\')
			}
			cur.WriteRune(r)
			escaped, escD = false, false
		case inS:
			if r == '\'' {
				inS = false
			} else {
				cur.WriteRune(r)
			}
		case inD:
			switch r {
			case '"':
				inD = false
			case '\\':
				escaped, escD = true, true
			default:
				cur.WriteRune(r)
			}
		default:
			switch r {
			case ' ', '\t':
				flush()
			case '\'':
				inS, inWord = true, true
			case '"':
				inD, inWord = true, true
			case '\\':
				escaped, inWord = true, true
			case ';', '&', '|', '<', '>', '(', ')', '$', '`', '\n', '\r':
				return nil, errors.New("shell syntax is not supported")
			default:
				cur.WriteRune(r)
				inWord = true
			}
		}
	}
	if inS || inD || escaped {
		return nil, errors.New("unterminated quote or escape")
	}
	flush()
	return args, nil
}
