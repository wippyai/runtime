// SPDX-License-Identifier: MPL-2.0

package sqliteconn

import "strings"

// rewriteDollarPlaceholders translates PostgreSQL-style numbered placeholders
// ($1, $2, ...) to SQLite's native numbered placeholders (?1, ?2, ...).
//
// SQLite treats $N as a named parameter and assigns parameter slots by order of
// first appearance, whereas ?N binds to the N-th positional argument regardless
// of order or gaps. Because '$' and '?' are both single ASCII bytes, rewriting
// preserves every byte offset in the query while leaving string literals,
// quoted identifiers, comments, identifiers containing '$', and non-numeric
// named parameters untouched.
func rewriteDollarPlaceholders(query string) string {
	if strings.IndexByte(query, '$') < 0 {
		return query
	}

	var b strings.Builder
	copied := 0
	n := len(query)

	for i := 0; i < n; {
		switch query[i] {
		case '\'', '"', '`':
			quote := query[i]
			i++
			for i < n {
				if query[i] == quote {
					i++
					if i < n && query[i] == quote {
						i++
						continue
					}
					break
				}
				i++
			}
		case '[':
			i++
			for i < n && query[i] != ']' {
				i++
			}
			if i < n {
				i++
			}
		case '-':
			if i+1 < n && query[i+1] == '-' {
				i += 2
				for i < n && query[i] != '\n' {
					i++
				}
				if i < n {
					i++
				}
				continue
			}
			i++
		case '/':
			if i+1 < n && query[i+1] == '*' {
				i += 2
				for i+1 < n && (query[i] != '*' || query[i+1] != '/') {
					i++
				}
				if i+1 < n {
					i += 2
				} else {
					i = n
				}
				continue
			}
			i++
		case '$':
			if i > 0 && isSQLIdentChar(query[i-1]) {
				i++
				continue
			}
			j := i + 1
			for j < n && isASCIIDigit(query[j]) {
				j++
			}
			if j == i+1 || !isPlaceholderEnd(query, j) {
				i = j
				continue
			}
			if copied == 0 {
				b.Grow(n)
			}
			b.WriteString(query[copied:i])
			b.WriteByte('?')
			b.WriteString(query[i+1 : j])
			copied = j
			i = j
		default:
			i++
		}
	}

	if copied == 0 {
		return query
	}
	b.WriteString(query[copied:])
	return b.String()
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isSQLIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '_' || c == '$' || c >= 0x80
}

func isPlaceholderEnd(query string, j int) bool {
	if j >= len(query) {
		return true
	}
	c := query[j]
	if isSQLIdentChar(c) || c == '(' {
		return false
	}
	if c == ':' && j+1 < len(query) && query[j+1] == ':' {
		return false
	}
	return true
}
