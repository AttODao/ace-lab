package policy

import (
	"fmt"
	"strings"
)

// TokenKind identifies a shell token emitted by LexShell.
type TokenKind uint8

const (
	TokWord TokenKind = iota
	TokOperator
	TokExpansion
	TokSubshell
)

// ShellToken is a single lexed token produced by LexShell.
type ShellToken struct {
	Kind         TokenKind
	Value        string
	Quoted       bool
	SingleQuoted bool
	JoinedPrev   bool
}

type lexState uint8

const (
	stateNormal lexState = iota
	stateSingleQuote
	stateDoubleQuote
	stateEscape
	stateDoubleQuoteEscape
)

type shellLexer struct {
	tokens         []ShellToken
	cur            strings.Builder
	hasWord        bool
	wordQuoted     bool
	wordSingleOnly bool
	wordJoinedPrev bool
	atWordBoundary bool
	state          lexState
}

func newShellLexer() *shellLexer {
	return &shellLexer{
		wordSingleOnly: true,
		atWordBoundary: true,
		state:          stateNormal,
	}
}

func (l *shellLexer) flushWord() {
	if l.hasWord {
		l.tokens = append(l.tokens, ShellToken{
			Kind:         TokWord,
			Value:        l.cur.String(),
			Quoted:       l.wordQuoted,
			SingleQuoted: l.wordQuoted && l.wordSingleOnly,
			JoinedPrev:   l.wordJoinedPrev,
		})
		l.cur.Reset()
		l.hasWord = false
		l.wordQuoted = false
		l.wordSingleOnly = true
		l.wordJoinedPrev = false
	}
}

func (l *shellLexer) beginWord() {
	if !l.hasWord {
		l.wordJoinedPrev = !l.atWordBoundary
		l.hasWord = true
		l.atWordBoundary = false
	}
}

func (l *shellLexer) emitExpansion(val string, quoted bool) {
	l.flushWord()
	l.tokens = append(l.tokens, ShellToken{
		Kind:       TokExpansion,
		Value:      val,
		Quoted:     quoted,
		JoinedPrev: !l.atWordBoundary,
	})
	l.atWordBoundary = false
}

func validateRawShellBytes(cmd string) error {
	for i := 0; i < len(cmd); i++ {
		b := cmd[i]
		if b == 0 {
			return fmt.Errorf("%w: NUL byte at offset %d", ErrPolicyDenied, i)
		}
		if b < 0x20 && b != '\t' && b != '\n' {
			return fmt.Errorf("%w: forbidden control byte 0x%02x at offset %d", ErrPolicyDenied, b, i)
		}
	}
	return nil
}

// LexShell tokenizes cmd using a deterministic single-pass byte state machine.
// It rejects NUL bytes, control bytes (< 0x20 except '\t' and '\n'), unclosed quotes,
// and trailing unescaped backslashes. Single-quoted content remains literal TokWord;
// expansions in normal and double-quoted contexts emit TokExpansion.
func LexShell(cmd string) ([]ShellToken, error) {
	if err := validateRawShellBytes(cmd); err != nil {
		return nil, err
	}
	l := newShellLexer()
	for i := 0; i < len(cmd); i++ {
		b := cmd[i]
		switch l.state {
		case stateSingleQuote:
			if b == '\'' {
				l.state = stateNormal
			} else {
				l.cur.WriteByte(b)
				l.hasWord = true
			}
		case stateDoubleQuote:
			i = l.stepDoubleQuote(cmd, i, b)
		case stateEscape:
			l.beginWord()
			l.cur.WriteByte(b)
			l.wordSingleOnly = false
			l.state = stateNormal
		case stateDoubleQuoteEscape:
			l.beginWord()
			l.cur.WriteByte(b)
			l.state = stateDoubleQuote
		case stateNormal:
			nextIdx, err := l.stepNormal(cmd, i, b)
			if err != nil {
				return nil, err
			}
			i = nextIdx
		}
	}
	return l.finish()
}

func (l *shellLexer) stepDoubleQuote(cmd string, i int, b byte) int {
	switch b {
	case '"':
		l.state = stateNormal
	case '\\':
		l.state = stateDoubleQuoteEscape
	case '`':
		l.emitExpansion("`", true)
	case '$':
		tok, adv, isExp := scanDollarExpansion(cmd, i, true)
		if isExp {
			l.emitExpansion(tok, true)
			return i + adv - 1
		}
		l.beginWord()
		l.cur.WriteByte(b)
	case '<':
		if i+1 < len(cmd) && cmd[i+1] == '(' {
			l.emitExpansion("<(", true)
			return i + 1
		}
		l.beginWord()
		l.cur.WriteByte(b)
	case '>':
		if i+1 < len(cmd) && cmd[i+1] == '(' {
			l.emitExpansion(">(", true)
			return i + 1
		}
		l.beginWord()
		l.cur.WriteByte(b)
	default:
		l.beginWord()
		l.cur.WriteByte(b)
	}
	return i
}

func (l *shellLexer) stepNormal(cmd string, i int, b byte) (int, error) {
	switch b {
	case ' ', '\t':
		l.flushWord()
		l.atWordBoundary = true
	case '\n':
		l.flushWord()
		l.tokens = append(l.tokens, ShellToken{Kind: TokOperator, Value: "\n"})
		l.atWordBoundary = true
	case '\'':
		l.beginWord()
		l.wordQuoted = true
		l.state = stateSingleQuote
	case '"':
		l.beginWord()
		l.wordQuoted = true
		l.wordSingleOnly = false
		l.state = stateDoubleQuote
	case '\\':
		l.state = stateEscape
	case ';':
		l.flushWord()
		l.tokens = append(l.tokens, ShellToken{Kind: TokOperator, Value: ";"})
		l.atWordBoundary = true
	case '&':
		l.flushWord()
		if i+1 < len(cmd) && cmd[i+1] == '&' {
			l.tokens = append(l.tokens, ShellToken{Kind: TokOperator, Value: "&&"})
			i++
		} else {
			l.tokens = append(l.tokens, ShellToken{Kind: TokOperator, Value: "&"})
		}
		l.atWordBoundary = true
	case '|':
		l.flushWord()
		if i+1 < len(cmd) && cmd[i+1] == '|' {
			l.tokens = append(l.tokens, ShellToken{Kind: TokOperator, Value: "||"})
			i++
		} else {
			l.tokens = append(l.tokens, ShellToken{Kind: TokOperator, Value: "|"})
		}
		l.atWordBoundary = true
	case '<':
		l.flushWord()
		if i+1 < len(cmd) && cmd[i+1] == '(' {
			l.emitExpansion("<(", false)
			i++
		} else if i+2 < len(cmd) && cmd[i+1] == '<' && cmd[i+2] == '<' {
			l.tokens = append(l.tokens, ShellToken{Kind: TokOperator, Value: "<<<"})
			i += 2
			l.atWordBoundary = true
		} else if i+1 < len(cmd) && cmd[i+1] == '<' {
			l.tokens = append(l.tokens, ShellToken{Kind: TokOperator, Value: "<<"})
			i++
			l.atWordBoundary = true
		} else {
			l.tokens = append(l.tokens, ShellToken{Kind: TokOperator, Value: "<"})
			l.atWordBoundary = true
		}
	case '>':
		l.flushWord()
		if i+1 < len(cmd) && cmd[i+1] == '(' {
			l.emitExpansion(">(", false)
			i++
		} else if i+1 < len(cmd) && cmd[i+1] == '>' {
			l.tokens = append(l.tokens, ShellToken{Kind: TokOperator, Value: ">>"})
			i++
			l.atWordBoundary = true
		} else {
			l.tokens = append(l.tokens, ShellToken{Kind: TokOperator, Value: ">"})
			l.atWordBoundary = true
		}
	case '(':
		l.flushWord()
		l.tokens = append(l.tokens, ShellToken{Kind: TokSubshell, Value: "("})
		l.atWordBoundary = true
	case ')':
		l.flushWord()
		l.tokens = append(l.tokens, ShellToken{Kind: TokSubshell, Value: ")"})
		l.atWordBoundary = true
	case '`':
		l.emitExpansion("`", false)
	case '$':
		if i+1 < len(cmd) && cmd[i+1] == '\'' {
			tok, adv, aerr := scanANSICQuote(cmd, i)
			if aerr != nil {
				return i, aerr
			}
			l.emitExpansion(tok, false)
			i += adv - 1
		} else {
			tok, adv, isExp := scanDollarExpansion(cmd, i, false)
			if isExp {
				l.emitExpansion(tok, false)
				i += adv - 1
			} else {
				l.beginWord()
				l.cur.WriteByte(b)
				l.wordSingleOnly = false
			}
		}
	default:
		l.beginWord()
		l.cur.WriteByte(b)
		l.wordSingleOnly = false
	}
	return i, nil
}

func (l *shellLexer) finish() ([]ShellToken, error) {
	switch l.state {
	case stateSingleQuote:
		return nil, fmt.Errorf("%w: unclosed single quote", ErrPolicyDenied)
	case stateDoubleQuote, stateDoubleQuoteEscape:
		return nil, fmt.Errorf("%w: unclosed double quote", ErrPolicyDenied)
	case stateEscape:
		return nil, fmt.Errorf("%w: trailing unescaped backslash", ErrPolicyDenied)
	}
	l.flushWord()
	return l.tokens, nil
}

func scanANSICQuote(s string, i int) (tok string, advance int, err error) {
	for j := i + 2; j < len(s); j++ {
		if s[j] == '\\' {
			if j+1 >= len(s) {
				return "", 0, fmt.Errorf("%w: unclosed ANSI-C quote", ErrPolicyDenied)
			}
			j++
			continue
		}
		if s[j] == '\'' {
			return s[i : j+1], j + 1 - i, nil
		}
	}
	return "", 0, fmt.Errorf("%w: unclosed ANSI-C quote", ErrPolicyDenied)
}

func scanDollarExpansion(s string, i int, inDoubleQuote bool) (tok string, advance int, ok bool) {
	if i+1 >= len(s) {
		return "", 0, false
	}
	next := s[i+1]
	switch next {
	case '(':
		return "$(", 2, true
	case '{':
		return "${", 2, true
	case '"':
		if inDoubleQuote {
			return "", 0, false
		}
		// Emit "$" with advance=1 so the following '"' enters stateDoubleQuote cleanly.
		return "$", 1, true
	case '\'':
		return "", 0, false
	}
	if isVarStart(next) {
		return s[i : i+2], 2, true
	}
	return "", 0, false
}

func isVarStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '@' || b == '*' || b == '?' || b == '#' || b == '!' || b == '-'
}

func isEnvAssignment(word string) bool {
	eq := strings.IndexByte(word, '=')
	if eq <= 0 {
		return false
	}
	name := word[:eq]
	if (name[0] < 'A' || name[0] > 'Z') && (name[0] < 'a' || name[0] > 'z') && name[0] != '_' {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}
