package protocol

import (
	_ "embed"
	"encoding/json"
	"reflect"
	"strings"
	"zcode2api/internal/server/fault"
	"zcode2api/internal/server/shared"
)

//go:embed zcode_system.json
var zcodeReleaseJSON []byte

type zcodeReleaseProfile struct {
	Version       string `json:"version"`
	MainSystem    []any  `json:"main_system"`
	FinishingWork string `json:"finishing_work"`
	MemoryNotes   string `json:"memory_notes"`
}

// The main template always includes both sections. Subagent can include each independently.
var zcodeRelease = func() zcodeReleaseProfile {
	var release zcodeReleaseProfile
	if err := json.Unmarshal(zcodeReleaseJSON, &release); err != nil {
		panic(err)
	}
	if release.Version == "" || len(release.MainSystem) != 3 {
		panic("zcode_system.json must contain a version and exactly three main system blocks")
	}
	dynamic := shared.Obj(release.MainSystem[2])
	dynamic["text"] = strings.Join([]string{shared.Str(dynamic["text"]), release.FinishingWork, release.MemoryNotes}, "\n\n")
	return release
}()

func ZCodeVersion() string {
	return zcodeRelease.Version
}

const (
	TemplateMain           = "main"
	TemplateSubagent       = "subagent"
	MaxCustomTemplateBytes = 256 << 10
)

type SystemTemplate struct {
	Mode                 string
	Custom               string
	InsertEnabled        bool
	HarnessEnabled       bool
	FilesEnabled         bool
	CommentsEnabled      bool
	FinishingWorkEnabled bool
	MemoryNotesEnabled   bool
}

func NewSystemTemplate(mode, custom string) (SystemTemplate, error) {
	if mode == "" {
		mode = TemplateMain
	}
	template := SystemTemplate{Mode: mode, Custom: custom}
	switch mode {
	case TemplateMain, TemplateSubagent:
	default:
		return template, fault.Invalid("模板模式仅支持 main 或 subagent")
	}
	if len(custom) > MaxCustomTemplateBytes {
		return template, fault.Invalid("自定义模板不能超过 256 KiB")
	}
	return template, nil
}

func (t SystemTemplate) SessionType() string {
	if t.Mode == TemplateSubagent {
		return "subagent"
	}
	return "main"
}

func (t SystemTemplate) QuerySource() string {
	if t.SessionType() == "subagent" {
		return "subagent"
	}
	return "main_turn"
}

// Only the TTL may change when combining cache controls. Preserve other
// attributes, such as scope, when comparing the two policies.
func fiveMinuteCacheControl(value any) shared.M {
	control := shared.Obj(value)
	if control["type"] != "ephemeral" {
		return nil
	}
	if ttl, present := control["ttl"]; present && ttl != "5m" && ttl != "1h" {
		return nil
	}
	return shared.Merge(control, shared.M{"ttl": "5m"})
}

func (p *PreparedRequest) applySystemTemplate(client []any, template SystemTemplate) error {
	prefix := zcodeRelease.MainSystem
	if template.SessionType() == "subagent" {
		// Identity is fixed; disabling every optional section leaves an empty body.
		prefix = []any{
			shared.M{"type": "text", "text": zcodeSubagentIdentity},
			shared.M{"type": "text", "text": subagentSystem(template)},
		}
	}
	system := append(append([]any{}, prefix...), client...)
	if len(system) == len(prefix) {
		p.Body["system"] = system
		return nil
	}
	mergeAt := len(prefix) - 1
	texts := []string{}
	var control any
	shortenedTTL := false
	for _, value := range system[mergeAt:] {
		block := shared.Obj(value)
		if shared.Str(block["type"]) != "text" {
			return fault.Invalid("系统前缀之后仅支持普通 text 系统块")
		}
		for key := range block {
			if key != "type" && key != "text" && key != "cache_control" {
				return fault.Invalid("系统块存在无法合并的字段")
			}
		}
		if text := shared.Str(block["text"]); template.Mode != TemplateSubagent || text != "" {
			texts = append(texts, text)
		}
		next := block["cache_control"]
		if next == nil {
			continue
		}
		if control == nil || reflect.DeepEqual(control, next) {
			control = next
			continue
		}
		// The fixed template has one caller-controlled breakpoint. Never
		// extend a short-lived segment to the longer requested lifetime.
		short := fiveMinuteCacheControl(control)
		if short == nil || !reflect.DeepEqual(short, fiveMinuteCacheControl(next)) {
			return fault.Invalid("不能保留多个不同的 system 缓存策略")
		}
		shortenedTTL = shortenedTTL || shared.Obj(control)["ttl"] == "1h" || shared.Obj(next)["ttl"] == "1h"
		control = short
	}
	last := shared.M{"type": "text", "text": strings.Join(texts, "\n\n")}
	if control != nil {
		last["cache_control"] = control
	}
	p.Body["system"] = append(system[:mergeAt], last)
	if shortenedTTL {
		p.Compatibility = append(p.Compatibility, "system-cache-ttl-mapped-to-5m")
	}
	return nil
}
