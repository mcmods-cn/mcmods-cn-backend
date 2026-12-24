package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// These are structural checks, not a claim about linguistic translation quality.
// Tokens that carry executable or navigational meaning must survive translation.
var aiProtectedTokens = regexp.MustCompile("(?s)^(?:```.*?```|~~~.*?~~~|\\{\\{[^{}]+\\}\\}|`[^`\\n]+`|\\{\\{?[A-Za-z_][A-Za-z0-9_.-]*\\}?\\}|https?://[^\\s<>\\]，。；：！？、）]+)")

func validateAITranslationResult(taskType string, rawPayload []byte, result map[string]any) error {
	var payload struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rawPayload, &payload); err != nil || len(payload.Items) == 0 || len(payload.Items) > 100 {
		return errors.New("AI translation source items are invalid")
	}
	fields := []string{"text"}
	if taskType == aiTaskPermissionTranslation {
		fields = []string{"name", "description"}
	}
	sources := make(map[string]map[string]any, len(payload.Items))
	for _, source := range payload.Items {
		key, ok := source["key"].(string)
		if !ok || strings.TrimSpace(key) == "" {
			return errors.New("AI translation source key is invalid")
		}
		if _, duplicate := sources[key]; duplicate {
			return errors.New("AI translation source contains duplicate keys")
		}
		for _, field := range fields {
			if _, ok := source[field].(string); !ok {
				return fmt.Errorf("AI translation source field %q is invalid", field)
			}
		}
		sources[key] = source
	}
	items, ok := result["items"].([]any)
	if !ok || len(result) != 1 || len(items) != len(sources) {
		return errors.New("AI translation result does not match the source item count")
	}
	seen := make(map[string]bool, len(items))
	for _, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if !ok || len(item) != len(fields)+1 {
			return errors.New("AI translation result has unexpected fields")
		}
		key, ok := item["key"].(string)
		source, exists := sources[key]
		if !ok || !exists || seen[key] {
			return errors.New("AI translation result has an unknown or duplicate key")
		}
		seen[key] = true
		for _, field := range fields {
			text, ok := item[field].(string)
			original := source[field].(string)
			if !ok || len(text) > 1<<20 || (strings.TrimSpace(original) == "") != (strings.TrimSpace(text) == "") {
				return fmt.Errorf("AI translation result field %q is missing or empty", field)
			}
			if !sameAIProtectedTokens(original, text) {
				return fmt.Errorf("AI translation result field %q damaged placeholders, code, or URLs", field)
			}
		}
	}
	return nil
}

func sameAIProtectedTokens(source, translated string) bool {
	counts := make(map[string]int)
	collectAIProtected(source, counts, 1)
	collectAIProtected(translated, counts, -1)
	for _, count := range counts {
		if count != 0 {
			return false
		}
	}
	return true
}

func decodeUniqueAIJSON(content string) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(content))
	value, err := decodeUniqueAIJSONValue(decoder, 0)
	if err != nil {
		return nil, err
	}
	if _, err = decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected content after the translation JSON")
	}
	return value, nil
}

func decodeUniqueAIJSONValue(decoder *json.Decoder, depth int) (any, error) {
	if depth > 64 {
		return nil, errors.New("translation JSON nesting is too deep")
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		for decoder.More() {
			token, err = decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := token.(string)
			if !ok {
				return nil, errors.New("translation JSON object key is invalid")
			}
			if _, exists := object[key]; exists {
				return nil, errors.New("translation JSON contains a duplicate field")
			}
			value, err := decodeUniqueAIJSONValue(decoder, depth+1)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		if token, err = decoder.Token(); err != nil || token != json.Delim('}') {
			return nil, errors.New("translation JSON object is incomplete")
		}
		return object, nil
	case json.Delim('['):
		array := make([]any, 0)
		for decoder.More() {
			value, err := decodeUniqueAIJSONValue(decoder, depth+1)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		if token, err = decoder.Token(); err != nil || token != json.Delim(']') {
			return nil, errors.New("translation JSON array is incomplete")
		}
		return array, nil
	default:
		if _, delim := token.(json.Delim); delim {
			return nil, errors.New("unexpected translation JSON delimiter")
		}
		return token, nil
	}
}

func aiTranslationReservationForPayload(taskType string, binding aiTaskModelConfig, model aiModelConfig, rawPayload []byte) (int64, error) {
	plan, err := planAITranslation(taskType, binding, model, rawPayload)
	return plan.preferred, err
}

type aiTokenPlan struct{ preferred, minimum int64 }

func planAITranslation(taskType string, binding aiTaskModelConfig, model aiModelConfig, rawPayload []byte) (aiTokenPlan, error) {
	prompt, err := buildTranslationPrompt(taskType, binding.Prompt, rawPayload)
	if err != nil {
		return aiTokenPlan{}, err
	}
	output, total, err := aiTranslationTokenReservation(model, prompt)
	if err != nil {
		return aiTokenPlan{}, err
	}
	// Keep a floor for JSON structure and a translation proportional to source
	// length. The worker clips max_tokens to the exact admitted remainder.
	var source struct {
		Items []struct {
			Text string `json:"text"`
		} `json:"items"`
	}
	if err = json.Unmarshal(rawPayload, &source); err != nil {
		return aiTokenPlan{}, err
	}
	floor := 64
	for _, item := range source.Items {
		floor += 32 + len(item.Text)
	}
	return aiTokenPlan{preferred: total, minimum: total - int64(output-min(output, floor))}, nil
}

// Scan inline destinations with balanced parentheses and escapes. Code spans
// and fenced code are opaque, so examples inside them are compared verbatim.
var aiMarkdownReference = regexp.MustCompile(`(?m)^[ \t]{0,3}\[[^\]\n]+\]:[ \t]*(<[^>\n]+>|\S+)`)

func collectAIProtected(text string, counts map[string]int, delta int) {
	for _, m := range aiMarkdownReference.FindAllStringSubmatch(text, -1) {
		counts["ref:"+m[1]] += delta
	}
	for i := 0; i < len(text); {
		if strings.HasPrefix(text[i:], "](") {
			start := i + 2
			for start < len(text) && (text[start] == ' ' || text[start] == '\t') {
				start++
			}
			j, depth := start, 0
		scan:
			for ; j < len(text); j++ {
				switch text[j] {
				case '\\':
					if j+1 < len(text) {
						j++
					}
				case '(':
					depth++
				case ')':
					if depth == 0 {
						break scan
					}
					depth--
				case ' ', '\n', '\t':
					if depth == 0 && text[start] != '<' {
						break scan
					}
				case '>':
					if text[start] == '<' {
						j++
						break scan
					}
				}
			}
			counts["link:"+text[start:j]] += delta
			i = j
			continue
		}
		if strings.ContainsRune("`~{h", rune(text[i])) {
			if loc := aiProtectedTokens.FindStringIndex(text[i:]); loc != nil && loc[0] == 0 {
				token := text[i : i+loc[1]]
				if strings.HasPrefix(token, "http") {
					token = strings.TrimRight(token, ".,;:!?，。；：！？、…）”’")
					if extra := strings.Count(token, ")") - strings.Count(token, "("); extra > 0 {
						for extra > 0 && strings.HasSuffix(token, ")") {
							token = token[:len(token)-1]
							extra--
						}
					}
				}
				counts[token] += delta
				i += loc[1]
				continue
			}
		}
		i++
	}
}
