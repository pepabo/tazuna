package runner

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/pkg/state"
)

// OutputFormat は plan / state diff / state drift の出力形式を表す。
//   - OutputFormatText: 人間向けのテキスト (従来の出力)
//   - OutputFormatJSON: 後段処理向けの JSON。stdout に 1 つのオブジェクトを書く
type OutputFormat string

const (
	OutputFormatText OutputFormat = "text"
	OutputFormatJSON OutputFormat = "json"
)

// outputFormatVersion は JSON 出力の formatVersion。
// フィールドの削除や意味の変更など、互換性のない変更をしたときに上げる。
const outputFormatVersion = 1

// ParseOutputFormat は "text" / "json" のいずれかを OutputFormat に変換する。
// 空文字列は text として扱う。
func ParseOutputFormat(s string) (OutputFormat, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", string(OutputFormatText):
		return OutputFormatText, nil
	case string(OutputFormatJSON):
		return OutputFormatJSON, nil
	default:
		return "", fmt.Errorf("invalid output format %q (expected text|json)", s)
	}
}

// writeJSON は v をインデント付きの JSON として w に書き出す (末尾に改行が付く)。
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	// diff に含まれる "<" / ">" / "&" をエスケープせずにそのまま出す。
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return errors.WithStack(err)
	}
	return nil
}

// planOutputJSON は `plan --output json` の出力。
type planOutputJSON struct {
	FormatVersion int                `json:"formatVersion"`
	HasChanges    bool               `json:"hasChanges"`
	Manifests     []planManifestJSON `json:"manifests"`
}

type planManifestJSON struct {
	Name    string           `json:"name"`
	Changes []planChangeJSON `json:"changes"`
}

type planChangeJSON struct {
	// Action は create / update / replace のいずれか。
	Action   planChangeKind   `json:"action"`
	Resource planResourceJSON `json:"resource"`
	// Diff は update / replace のときの unified diff (Secret の値は伏せたもの)。create では省略する。
	Diff string `json:"diff,omitempty"`
}

type planResourceJSON struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
}

// stateKeyResourceJSON は state key が指すリソース。
type stateKeyResourceJSON struct {
	Group     string `json:"group"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// newStateKeyResourceJSON は state key をパースしてリソース情報を返す。パースできなければ nil。
func newStateKeyResourceJSON(key string) *stateKeyResourceJSON {
	parsed, err := state.ParseStateKey(key)
	if err != nil {
		return nil
	}
	return &stateKeyResourceJSON{
		Group:     parsed.Group,
		Kind:      parsed.Kind,
		Namespace: parsed.Namespace,
		Name:      parsed.Name,
	}
}

// stateDiffOutputJSON は `state diff --output json` の出力。
type stateDiffOutputJSON struct {
	FormatVersion int                     `json:"formatVersion"`
	HasChanges    bool                    `json:"hasChanges"`
	Manifests     []stateDiffManifestJSON `json:"manifests"`
}

type stateDiffManifestJSON struct {
	Name    string               `json:"name"`
	Entries []stateDiffEntryJSON `json:"entries"`
}

type stateDiffEntryJSON struct {
	// Status は added / modified / removed / always-sync のいずれか。
	Status   state.DiffType        `json:"status"`
	Key      string                `json:"key"`
	Resource *stateKeyResourceJSON `json:"resource,omitempty"`
	OldHash  string                `json:"oldHash,omitempty"`
	NewHash  string                `json:"newHash,omitempty"`
}

func newStateDiffManifestJSON(name string, entries []state.DiffEntry) stateDiffManifestJSON {
	out := stateDiffManifestJSON{Name: name, Entries: make([]stateDiffEntryJSON, 0, len(entries))}
	for _, e := range entries {
		out.Entries = append(out.Entries, stateDiffEntryJSON{
			Status:   e.DiffType,
			Key:      e.Key,
			Resource: newStateKeyResourceJSON(e.Key),
			OldHash:  e.OldHash,
			NewHash:  e.NewHash,
		})
	}
	return out
}

// stateDriftOutputJSON は `state drift --output json` の出力。
type stateDriftOutputJSON struct {
	FormatVersion int                      `json:"formatVersion"`
	HasDrift      bool                     `json:"hasDrift"`
	Manifests     []stateDriftManifestJSON `json:"manifests"`
}

type stateDriftManifestJSON struct {
	Name    string                `json:"name"`
	Entries []stateDriftEntryJSON `json:"entries"`
}

type stateDriftEntryJSON struct {
	// Status は live-drifted / live-missing のいずれか。
	Status     DriftType             `json:"status"`
	Key        string                `json:"key"`
	Resource   *stateKeyResourceJSON `json:"resource,omitempty"`
	StoredHash string                `json:"storedHash,omitempty"`
	LiveHash   string                `json:"liveHash,omitempty"`
}

func newStateDriftManifestJSON(name string, entries []DriftEntry) stateDriftManifestJSON {
	out := stateDriftManifestJSON{Name: name, Entries: make([]stateDriftEntryJSON, 0, len(entries))}
	for _, e := range entries {
		out.Entries = append(out.Entries, stateDriftEntryJSON{
			Status:     e.DriftType,
			Key:        e.Key,
			Resource:   newStateKeyResourceJSON(e.Key),
			StoredHash: e.StoredHash,
			LiveHash:   e.LiveHash,
		})
	}
	return out
}
