package httpapi

import (
	"sort"
	"strings"
)

func matchRoleTemplateCode(templateCode string, roleCode string) (map[string]string, bool) {
	templateParts := strings.Split(templateCode, ".")
	roleParts := strings.Split(roleCode, ".")
	if len(templateParts) != len(roleParts) {
		return nil, false
	}
	variables := make(map[string]string)
	for index, templatePart := range templateParts {
		rolePart := roleParts[index]
		if name, ok := templateVariableName(templatePart); ok {
			if rolePart == "" {
				return nil, false
			}
			for k, existing := range variables {
				if strings.EqualFold(k, name) {
					if existing != rolePart {
						return nil, false
					}
					name = k
					break
				}
			}
			variables[name] = rolePart
			continue
		}
		if templatePart != rolePart {
			return nil, false
		}
	}
	if len(variables) == 0 {
		return nil, false
	}
	return variables, true
}

func templateVariableName(segment string) (string, bool) {
	if len(segment) < 3 {
		return "", false
	}
	if (segment[0] == '[' && segment[len(segment)-1] == ']') || (segment[0] == '<' && segment[len(segment)-1] == '>') {
		name := segment[1 : len(segment)-1]
		if name != "" {
			return name, true
		}
	}
	return "", false
}

// Expand placeholders in a single pass. A bound value is data and cannot
// introduce another substitution. Match both supported role syntaxes and
// the brace spelling used by permission names.
func applyRoleVariables(code string, variables map[string]string) string {
	var out strings.Builder
	for len(code) > 0 {
		start := strings.IndexAny(code, "[<{")
		if start < 0 {
			out.WriteString(code)
			break
		}
		out.WriteString(code[:start])
		closer := byte(']')
		switch code[start] {
		case '<':
			closer = '>'
		case '{':
			closer = '}'
		}
		code = code[start:]
		stop := strings.IndexByte(code, closer)
		if stop < 0 {
			out.WriteString(code)
			break
		}
		name := code[1:stop]
		replacement := code[:stop+1]
		for k, v := range variables {
			if strings.EqualFold(k, name) {
				replacement = v
				break
			}
		}
		out.WriteString(replacement)
		code = code[stop+1:]
	}
	return out.String()
}

func applyRoleVariablesToCodes(codes []string, variables map[string]string) []string {
	result := make([]string, 0, len(codes))
	for _, code := range codes {
		result = append(result, applyRoleVariables(code, variables))
	}
	return normalizeCodes(result)
}

func roleTemplateSuffix(variables map[string]string) string {
	names := make([]string, 0, len(variables))
	for name := range variables {
		names = append(names, name)
	}
	sort.Strings(names)
	values := make([]string, 0, len(variables))
	for _, name := range names {
		values = append(values, variables[name])
	}
	if len(values) == 0 {
		return ""
	}
	return strings.Join(values, ".")
}
