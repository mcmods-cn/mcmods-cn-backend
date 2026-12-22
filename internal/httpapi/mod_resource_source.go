package httpapi

import "strings"

const (
	modIconSmall = "icon_32"
	modIconLarge = "icon_128"
	modRender    = "render"
)

type modResourceSource struct {
	site, kind, variant string
	edge                int
}

func parseModResourceUploadSource(source string) (modResourceSource, bool) {
	p := strings.Split(strings.ToLower(strings.TrimSpace(source)), ":")
	if len(p) != 4 || p[0] != "mod_resource" || !validModSiteID(p[1]) || normalizeObjectSegment(p[2]) == "" || strings.Trim(p[2], "abcdefghijklmnopqrstuvwxyz0123456789_.-") != "" {
		return modResourceSource{}, false
	}
	v := modResourceSource{site: p[1], kind: p[2], variant: p[3]}
	switch v.variant {
	case modIconSmall:
		v.edge = 32
	case modIconLarge:
		v.edge = 128
	case modRender, "render_256":
		v.variant = modRender
	case "icon": // Unsized catalog artwork has no matching editor slot.
	default:
		return modResourceSource{}, false
	}
	return v, true
}
func isModResourceRenderUploadSource(source string) bool {
	v, ok := parseModResourceUploadSource(source)
	return ok && v.variant == modRender
}
