// Package sqlguard implements the SQL text guardrails for execute_sql.
//
// It uses a small T-SQL-aware lexer so semicolons, keywords, and comments
// inside string literals, quoted identifiers, bracketed identifiers, or
// comments are ignored when classifying a statement.
package sqlguard

import (
	"fmt"
	"strings"
	"unicode"
)

type tokenKind int

const (
	tokenWord tokenKind = iota
	tokenString
	tokenQuotedIdent
	tokenBracketIdent
	tokenLParen
	tokenRParen
	tokenSemicolon
	tokenOther
)

type token struct {
	kind  tokenKind
	text  string
	upper string
}

var (
	withTerminalReadOnly = map[string]bool{
		"SELECT": true,
	}
	withTerminalWrite = map[string]bool{
		"SELECT": true,
		"INSERT": true,
		"UPDATE": true,
		"DELETE": true,
		"MERGE":  true,
	}
	dmlStatements = map[string]bool{
		"INSERT": true,
		"UPDATE": true,
		"DELETE": true,
		"MERGE":  true,
	}
	execStatements = map[string]bool{
		"EXEC":    true,
		"EXECUTE": true,
	}
	alwaysBlocked = map[string]bool{
		"CREATE":      true,
		"ALTER":       true,
		"DROP":        true,
		"TRUNCATE":    true,
		"GRANT":       true,
		"REVOKE":      true,
		"DENY":        true,
		"BACKUP":      true,
		"RESTORE":     true,
		"DBCC":        true,
		"USE":         true,
		"SET":         true,
		"DECLARE":     true,
		"BEGIN":       true,
		"COMMIT":      true,
		"ROLLBACK":    true,
		"WAITFOR":     true,
		"KILL":        true,
		"SHUTDOWN":    true,
		"RECONFIGURE": true,
		"CHECKPOINT":  true,
		"BULK":        true,
		"LOAD":        true,
	}
	statementStarters = map[string]bool{
		"SELECT":      true,
		"INSERT":      true,
		"UPDATE":      true,
		"DELETE":      true,
		"MERGE":       true,
		"EXEC":        true,
		"EXECUTE":     true,
		"CREATE":      true,
		"ALTER":       true,
		"DROP":        true,
		"TRUNCATE":    true,
		"GRANT":       true,
		"REVOKE":      true,
		"DENY":        true,
		"BACKUP":      true,
		"RESTORE":     true,
		"DBCC":        true,
		"USE":         true,
		"SET":         true,
		"DECLARE":     true,
		"BEGIN":       true,
		"COMMIT":      true,
		"ROLLBACK":    true,
		"WAITFOR":     true,
		"KILL":        true,
		"SHUTDOWN":    true,
		"RECONFIGURE": true,
		"CHECKPOINT":  true,
		"BULK":        true,
	}
)

// Validate checks that sql is a single statement permitted by the mode.
// allowWrite enables DML and EXEC/EXECUTE; DDL and administrative statements
// are always rejected.
func Validate(sql string, allowWrite bool) error {
	tokens, err := tokenize(sql)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return fmt.Errorf("SQL statement is empty")
	}

	semicolonIndex := -1
	for i, tok := range tokens {
		if tok.kind == tokenSemicolon {
			if semicolonIndex != -1 {
				return fmt.Errorf("multiple SQL statements are not allowed")
			}
			semicolonIndex = i
		}
	}
	if semicolonIndex != -1 && semicolonIndex != len(tokens)-1 {
		return fmt.Errorf("multiple SQL statements are not allowed: semicolon is only permitted at the end")
	}
	if semicolonIndex == len(tokens)-1 {
		tokens = tokens[:semicolonIndex]
	}
	if len(tokens) == 0 {
		return fmt.Errorf("SQL statement is empty")
	}

	first := tokens[0]
	if first.kind != tokenWord {
		return fmt.Errorf("unsupported SQL statement: statement must begin with a SQL keyword")
	}
	keyword := first.upper

	if keyword == "WITH" {
		terminal, ok := withTerminalKeyword(tokens[1:])
		if !ok {
			return fmt.Errorf("WITH statement must end in a top-level statement keyword")
		}
		if allowWrite {
			if !withTerminalWrite[terminal] {
				return fmt.Errorf("WITH statement ending in %s is not allowed", terminal)
			}
		} else {
			if !withTerminalReadOnly[terminal] {
				return fmt.Errorf("WITH statement ending in %s is not allowed in read-only mode", terminal)
			}
		}
		if terminal == "SELECT" && containsWord(tokens, "INTO") {
			return fmt.Errorf("SELECT INTO is not allowed")
		}
		return nil
	}

	switch {
	case keyword == "SELECT":
		if containsWord(tokens, "INTO") {
			return fmt.Errorf("SELECT INTO is not allowed")
		}
		return nil
	case dmlStatements[keyword]:
		if !allowWrite {
			return fmt.Errorf("statement %s is not allowed in read-only mode", keyword)
		}
		return nil
	case execStatements[keyword]:
		if !allowWrite {
			return fmt.Errorf("statement %s is not allowed in read-only mode", keyword)
		}
		return nil
	case alwaysBlocked[keyword]:
		return fmt.Errorf("statement %s is always blocked", keyword)
	default:
		if allowWrite {
			return fmt.Errorf("statement %s is not allowed", keyword)
		}
		return fmt.Errorf("statement %s is not allowed in read-only mode", keyword)
	}
}

func withTerminalKeyword(tokens []token) (string, bool) {
	depth := 0
	for _, tok := range tokens {
		switch tok.kind {
		case tokenLParen:
			depth++
		case tokenRParen:
			if depth > 0 {
				depth--
			}
		case tokenWord:
			if depth == 0 && statementStarters[tok.upper] {
				return tok.upper, true
			}
		}
	}
	return "", false
}

func containsWord(tokens []token, word string) bool {
	for _, tok := range tokens {
		if tok.kind == tokenWord && tok.upper == word {
			return true
		}
	}
	return false
}

func tokenize(sql string) ([]token, error) {
	runes := []rune(sql)
	var tokens []token
	for i := 0; i < len(runes); {
		r := runes[i]
		if unicode.IsSpace(r) {
			i++
			continue
		}
		switch {
		case r == '-' && i+1 < len(runes) && runes[i+1] == '-':
			i += 2
			for i < len(runes) && runes[i] != '\n' {
				i++
			}
		case r == '/' && i+1 < len(runes) && runes[i+1] == '*':
			start := i
			i += 2
			depth := 1
			for i < len(runes) && depth > 0 {
				if runes[i] == '/' && i+1 < len(runes) && runes[i+1] == '*' {
					depth++
					i += 2
				} else if runes[i] == '*' && i+1 < len(runes) && runes[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			if depth != 0 {
				return nil, fmt.Errorf("unterminated block comment at offset %d", start)
			}
		case r == '\'':
			start := i
			i++
			closed := false
			for i < len(runes) {
				if runes[i] == '\'' {
					if i+1 < len(runes) && runes[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated string literal at offset %d", start)
			}
			tokens = append(tokens, token{kind: tokenString})
		case r == '"':
			start := i
			i++
			var b strings.Builder
			closed := false
			for i < len(runes) {
				if runes[i] == '"' {
					if i+1 < len(runes) && runes[i+1] == '"' {
						b.WriteRune('"')
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				b.WriteRune(runes[i])
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated quoted identifier at offset %d", start)
			}
			text := b.String()
			tokens = append(tokens, token{kind: tokenQuotedIdent, text: text, upper: strings.ToUpper(text)})
		case r == '[':
			start := i
			i++
			var b strings.Builder
			closed := false
			for i < len(runes) {
				if runes[i] == ']' {
					if i+1 < len(runes) && runes[i+1] == ']' {
						b.WriteRune(']')
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				b.WriteRune(runes[i])
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated bracketed identifier at offset %d", start)
			}
			text := b.String()
			tokens = append(tokens, token{kind: tokenBracketIdent, text: text, upper: strings.ToUpper(text)})
		case isWordStart(r):
			start := i
			i++
			for i < len(runes) && isWordPart(runes[i]) {
				i++
			}
			text := string(runes[start:i])
			tokens = append(tokens, token{kind: tokenWord, text: text, upper: strings.ToUpper(text)})
		case r == '(':
			tokens = append(tokens, token{kind: tokenLParen, text: "("})
			i++
		case r == ')':
			tokens = append(tokens, token{kind: tokenRParen, text: ")"})
			i++
		case r == ';':
			tokens = append(tokens, token{kind: tokenSemicolon, text: ";"})
			i++
		default:
			tokens = append(tokens, token{kind: tokenOther, text: string(r)})
			i++
		}
	}
	return tokens, nil
}

func isWordStart(r rune) bool {
	return unicode.IsLetter(r) || r == '_' || r == '@' || r == '$' || r == '#'
}

func isWordPart(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '@' || r == '$' || r == '#'
}
