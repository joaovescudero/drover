package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
)

func TestProjectFieldsShowEverySettableKey(t *testing.T) {
	var p config.Project
	for _, k := range config.Keys(config.ExternalWrites{}) {
		if err := config.SetKey(&p.ExternalWrites, k, "true"); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(projectFields(&p))
	var m map[string]any
	json.Unmarshal(raw, &m)
	for _, k := range config.Keys(config.ProjectSettings{}) {
		var cur any = m
		for _, part := range strings.Split(k, ".") {
			obj, ok := cur.(map[string]any)
			if !ok {
				cur = nil
				break
			}
			cur, ok = obj[part]
			if !ok {
				t.Errorf("settable key %s is missing from ProjectInfo.Base/Effective", k)
				break
			}
		}
	}
}
