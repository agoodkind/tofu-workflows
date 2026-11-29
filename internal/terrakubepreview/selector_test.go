package terrakubepreview

import (
	"errors"
	"runtime/debug"
	"testing"
)

const (
	firstBuildRevision = "1111111111111111111111111111111111111111"
	nextBuildRevision  = "2222222222222222222222222222222222222222"
	dirtyBuildValue    = "true"
)

func TestValidateSelectorRequiresMatchingCleanBuilds(t *testing.T) {
	differentCommand := selectorBuild(firstBuildRevision, cleanBuildValue)
	differentCommand.Path = selectorName

	for _, scenario := range []struct {
		name     string
		selector *debug.BuildInfo
		preview  *debug.BuildInfo
		wantErr  bool
	}{
		{"first release", selectorBuild(firstBuildRevision, cleanBuildValue), selectorBuild(firstBuildRevision, cleanBuildValue), false},
		{"next release", selectorBuild(nextBuildRevision, cleanBuildValue), selectorBuild(nextBuildRevision, cleanBuildValue), false},
		{"different releases", selectorBuild(firstBuildRevision, cleanBuildValue), selectorBuild(nextBuildRevision, cleanBuildValue), true},
		{"wrong command", differentCommand, selectorBuild(firstBuildRevision, cleanBuildValue), true},
		{"missing selector metadata", nil, selectorBuild(firstBuildRevision, cleanBuildValue), true},
		{"missing preview metadata", selectorBuild(firstBuildRevision, cleanBuildValue), nil, true},
		{"missing selector revision", selectorBuild("", cleanBuildValue), selectorBuild(firstBuildRevision, cleanBuildValue), true},
		{"missing preview revision", selectorBuild(firstBuildRevision, cleanBuildValue), selectorBuild("", cleanBuildValue), true},
		{"missing both revisions", selectorBuild("", cleanBuildValue), selectorBuild("", cleanBuildValue), true},
		{"dirty selector", selectorBuild(firstBuildRevision, dirtyBuildValue), selectorBuild(firstBuildRevision, cleanBuildValue), true},
		{"dirty preview", selectorBuild(firstBuildRevision, cleanBuildValue), selectorBuild(firstBuildRevision, dirtyBuildValue), true},
		{"missing selector clean flag", selectorBuild(firstBuildRevision, ""), selectorBuild(firstBuildRevision, cleanBuildValue), true},
		{"missing preview clean flag", selectorBuild(firstBuildRevision, cleanBuildValue), selectorBuild(firstBuildRevision, ""), true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			err := validateSelector(scenario.selector, scenario.preview)
			if (err != nil) != scenario.wantErr || scenario.wantErr && !errors.Is(err, errSelector) {
				t.Fatalf("validate selector: %v; want rejection %t", err, scenario.wantErr)
			}
		})
	}
}

func selectorBuild(revision, modified string) *debug.BuildInfo {
	return &debug.BuildInfo{
		Path: selectorModulePath,
		Settings: []debug.BuildSetting{
			{Key: buildRevisionKey, Value: revision},
			{Key: buildModifiedKey, Value: modified},
		},
	}
}
