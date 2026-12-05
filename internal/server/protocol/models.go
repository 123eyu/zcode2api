package protocol

import "strings"

const (
	ModelGLM54      = "GLM-5.4"
	ModelGLM55      = "GLM-5.5"
	ModelGLM53Flash = "GLM-5.3-Flash"
	ContextWindow   = 1_000_000
	MaxOutputTokens = 128_000
)

func SupportedModels() []string {
	return []string{ModelGLM54, ModelGLM55, ModelGLM53Flash}
}

// CanonicalModel accepts upstream IDs only. Client aliases are resolved by the gateway.
func CanonicalModel(name string) string {
	name = strings.TrimSpace(name)
	for _, id := range SupportedModels() {
		if strings.EqualFold(name, id) {
			return id
		}
	}
	return ""
}
