package terrakubequeue

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/agoodkind/tofu-workflows/internal/terrakubequeue/reconcile"
)

func TestProgressTableRepeatsRunColumns(t *testing.T) {
	jobs := make([]trackedJob, 1000)
	for i := range jobs {
		jobs[i] = trackedJob{
			workspaceName: fmt.Sprintf("workspace-%d", i),
			status:        reconcile.StatusPending,
		}
	}

	jobs[len(jobs)-1].checkID = 164368909106
	pages, err := renderCommentsWithDetails("", "", runKindPlan, "", "", jobs, false)
	if err != nil {
		t.Fatal(err)
	}

	if len(pages) < 2 {
		t.Fatal("expected multiple progress comments")
	}

	for _, page := range pages {
		if !strings.Contains(page, "<th>GitHub Check</th><th>Terrakube Run</th>") ||
			!strings.Contains(page, `<td valign="top">-</td><td valign="top">-</td>`) {
			t.Fatalf("unexpected progress table: %.500s", page)
		}
	}

	if !strings.Contains(
		pages[len(pages)-1],
		`<td valign="top">164368909106</td><td valign="top">-</td>`,
	) {
		t.Fatal("expected a plain check ID and a missing Terrakube run")
	}
}

func changedWorkspace(name, actions string) trackedJob {
	return trackedJob{
		workspaceName: name,
		status:        reconcile.StatusCompleted,
		counts:        resourceCounts{hasCounts: true, change: 1},
		output:        openTofuActions + "\n\n" + actions + "\nPlan: 0 to add, 1 to change, 0 to destroy.",
	}
}

func TestPlanCommentSharesSpaceAcrossWorkspaces(t *testing.T) {
	const update = "  # module.access.realm.example will be updated in-place\n" +
		"  ~ resource \"realm\" \"example\" {\n      ~ default = false -> true\n    }"
	var jobs []trackedJob

	for _, name := range []string{"p8z68", "r640", "vp6670", "xr11"} {
		job := changedWorkspace(name, update)
		job.output = strings.Repeat(
			"Warning: Incomplete lock file information for providers\n",
			400,
		) + job.output
		jobs = append(jobs, job)
	}

	check := func() {
		t.Helper()

		pages, renderErr := renderPlanResults(
			planCommentHeading,
			"abc1234",
			planConfig{},
			jobs,
			false,
			nil,
		)
		if renderErr != nil {
			t.Fatal(renderErr)
		}

		if len(pages) != 1 {
			t.Fatalf("got %d comments for a plan that fits in one", len(pages))
		}

		table, details, found := strings.Cut(pages[0], "</table>")
		if !found || strings.Contains(table, "<details>") ||
			strings.Count(table, "<tr>") != len(jobs)+1 ||
			strings.Count(details, "<details>") != 4 ||
			strings.Count(details, "+       default = true") != 4 ||
			strings.Contains(details, "Warning:") ||
			strings.Contains(details, "truncated") {
			t.Fatalf("unexpected summary or diff: %.800s", pages[0])
		}
	}

	check()

	for i := 0; i < 10; i++ {
		jobs = append(
			jobs,
			trackedJob{
				workspaceName: fmt.Sprintf("unchanged-%d", i),
				status:        reconcile.StatusNoChanges,
			},
		)
	}

	jobs[2] = changedWorkspace(
		"vp6670",
		strings.Replace(
			update,
			"      ~ default",
			strings.Repeat("      + item = true\n", 1200)+"      ~ default",
			1,
		),
	)
	check()
}

func TestPlanCommentsKeepCompleteResourcesAndOversizedFields(t *testing.T) {
	resource := func(name, value string) string {
		return fmt.Sprintf(
			"  # example.%s will be created\n  + resource \"example\" %q {\n      + text = %q\n    }",
			name,
			name,
			value,
		)
	}

	for _, size := range []int{31000, 135000} {
		value := strings.Repeat("界", size/3)
		actions := resource("one", value) + "\n\n" + resource("two", value)
		job := changedWorkspace("network & dns", actions)
		job.workspaceID = submitTestAlphaWSID
		job.jobID = "41"
		pages, renderErr := renderPlanResults(
			planCommentHeading,
			"abc1234",
			planConfig{dashboardURL: testDashboardURL, organization: submitTestOrgID},
			[]trackedJob{job},
			false,
			nil,
		)
		if renderErr != nil {
			t.Fatal(renderErr)
		}

		if len(pages) < 2 || !strings.Contains(pages[0], "example.one") {
			t.Fatal("expected the diff to start below the table and continue in linked comments")
		}

		if !strings.Contains(pages[0], "<td><code>network &amp; dns</code></td>") {
			t.Fatal("the table must escape the workspace name")
		}

		if size < maxCommentBytes &&
			(len(pages) != 2 || !strings.Contains(
				pages[0],
				"example.one",
			) || !strings.Contains(pages[1], "example.two")) {
			t.Fatal("each resource should fit on its own page")
		}

		var collected strings.Builder

		linkBeforeDiff := submitTestAlphaWSID + `/runs/41">View Terrakube run #41</a>` + "\n\n```diff"

		for _, page := range pages {
			if !strings.Contains(page, "<summary><code>network &amp; dns</code></summary>") {
				t.Fatal("each part must escape the workspace name")
			}

			if !strings.Contains(page, linkBeforeDiff) {
				t.Fatal("each part of the diff needs its workspace run link")
			}

			if !utf8.ValidString(page) || len(page)+continuationOverhead > maxCommentBytes ||
				strings.Count(page, "<details>") != strings.Count(page, "</details>") {
				t.Fatalf("invalid comment with %d bytes", len(page))
			}

			for _, section := range strings.Split(page, "```diff\n")[1:] {
				content, _, closed := strings.Cut(section, "\n```\n")
				if !closed {
					t.Fatal("missing closing diff fence")
				}

				collected.WriteString(content)
			}
		}

		if collected.String() != planChanges(job.output) {
			t.Fatal("splitting the plan lost or duplicated content")
		}
	}
}
