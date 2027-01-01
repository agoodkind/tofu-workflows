package terrakubequeue

import (
	"embed"
	"fmt"
	"log/slog"
	"strings"
	"text/template"
)

//go:embed comment.tmpl workspace.tmpl
var commentFiles embed.FS

//go:embed marker.tmpl
var markerTemplate string

var (
	commentTemplates          = template.Must(template.ParseFS(commentFiles, "*.tmpl"))
	markerStart, markerEnd, _ = strings.Cut(strings.TrimSpace(markerTemplate), "{{key}}")
	planCommentMarker         = markerStart + "terrakube-plan" + markerEnd
	mainPlanMarker            = markerStart + "terrakube-main-plan" + markerEnd
	applyCommentMarker        = markerStart + "terrakube-apply" + markerEnd
)

type headingData struct {
	Title, Commit string
}

type destroyWarning struct {
	Total int
	Label string
}

type dependencyWarning struct {
	Downstream, Upstream string
}

type maintenanceWarning struct {
	Workspaces []string
	Label      string
}

type continuationLink struct {
	Number int
	ID     int64
}

type templateInput interface {
	string | bool | int | headingData | planFailure | destroyWarning | []dependencyWarning |
		maintenanceWarning | continuationLink | rowData | detailsHeader
}

func renderTemplate[T templateInput](name string, data T) (string, error) {
	var body strings.Builder
	if err := commentTemplates.ExecuteTemplate(&body, name, data); err != nil {
		slog.Error("render Terrakube comment", "template", name, "err", err)

		return "", fmt.Errorf("render Terrakube comment template %q: %w", name, err)
	}

	return body.String(), nil
}
