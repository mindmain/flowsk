// File question_helpers.go provides shared JSON encoding/decoding and search
// tokenization helpers used by both SQLite and PostgreSQL `QuestionRepository`
// implementations.
package db

import (
	"encoding/json"
	"strings"
	"unicode"

	"github.com/mindmain/flowsk/internal/domain/question"
)

// EncodeQuestionOptionsJSON serializes structured question options into a compact
// JSON array string (defaulting to `"[]"` when empty).
func EncodeQuestionOptionsJSON(opts []question.Option) string {
	if len(opts) == 0 {
		return "[]"
	}
	b, err := json.Marshal(opts)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// DecodeQuestionOptionsJSON decodes a JSON array string back into question.Option
// items, returning nil on empty or malformed payloads.
func DecodeQuestionOptionsJSON(raw string) []question.Option {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil
	}
	var out []question.Option
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	return out
}

// EncodeSelectedOptionIDsJSON serializes selected option IDs into a compact JSON
// array string (defaulting to `"[]"` when empty).
func EncodeSelectedOptionIDsJSON(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	b, err := json.Marshal(ids)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// DecodeSelectedOptionIDsJSON decodes a JSON array string back into selected
// option identifiers, returning nil on empty or malformed payloads.
func DecodeSelectedOptionIDsJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	return out
}

// TokenizeQuestionSearchTerms splits a raw search string into unique lowercase
// whitespace-separated tokens suitable for FTS5/GIN and conjunctive substring search.
func TokenizeQuestionSearchTerms(raw string) []string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(raw)))
	if len(fields) == 0 {
		return nil
	}
	out := make([]string, 0, len(fields))
	seen := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		if _, ok := seen[f]; ok {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	return out
}

// ExtractAlnumSearchTerms keeps only terms containing at least one Unicode letter
// or digit for safe native FTS5 / PostgreSQL `to_tsquery` execution.
func ExtractAlnumSearchTerms(terms []string) []string {
	var out []string
	for _, t := range terms {
		hasAlnum := false
		for _, r := range t {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				hasAlnum = true
				break
			}
		}
		if hasAlnum {
			out = append(out, t)
		}
	}
	return out
}

// BuildPostgresPrefixTSQuery converts caller-supplied search tokens into a safe
// PostgreSQL `to_tsquery('simple', ...)` conjunctive prefix expression using only
// Unicode alphanumeric segments separated by `&`.
func BuildPostgresPrefixTSQuery(terms []string) string {
	var parts []string
	seen := make(map[string]struct{}, len(terms))
	for _, raw := range terms {
		var word strings.Builder
		flush := func() {
			if word.Len() == 0 {
				return
			}
			tok := word.String()
			word.Reset()
			if _, ok := seen[tok]; ok {
				return
			}
			seen[tok] = struct{}{}
			parts = append(parts, tok+":*")
		}
		for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				word.WriteRune(r)
			} else {
				flush()
			}
		}
		flush()
	}
	return strings.Join(parts, " & ")
}

// QuestionMatchesAllTerms reports whether every lowercase token in terms occurs
// somewhere across q's identifier, title, context, option labels/descriptions, or answer.
func QuestionMatchesAllTerms(q question.Question, terms []string) bool {
	if len(terms) == 0 {
		return true
	}
	var b strings.Builder
	b.WriteString(strings.ToLower(q.Identifier))
	b.WriteByte('\n')
	b.WriteString(strings.ToLower(q.Title))
	b.WriteByte('\n')
	b.WriteString(strings.ToLower(q.Context))
	b.WriteByte('\n')
	for _, opt := range q.Options {
		b.WriteString(strings.ToLower(opt.Label))
		b.WriteByte('\n')
		b.WriteString(strings.ToLower(opt.Description))
		b.WriteByte('\n')
	}
	b.WriteString(strings.ToLower(q.Answer))
	haystack := b.String()
	for _, t := range terms {
		if !strings.Contains(haystack, t) {
			return false
		}
	}
	return true
}
