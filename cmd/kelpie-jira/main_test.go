package main

import (
	"regexp"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestParse(t *testing.T) {
	for in, want := range map[string]string{
		"PROJ-123":      "jira:PROJ-123",
		" proj-123 ":    "jira:PROJ-123",
		"MY_PROJ-7":     "jira:MY_PROJ-7",
		"jira:PROJ-123": "jira:PROJ-123",
		"Jira:proj-7":   "jira:PROJ-7",
		"https://acme.atlassian.net/browse/PROJ-123":                                                                  "jira:PROJ-123",
		"https://acme.atlassian.net/browse/proj-123/":                                                                 "jira:PROJ-123",
		"https://acme.atlassian.net/browse/PROJ-123?focusedCommentId=99#comment-99":                                   "jira:PROJ-123",
		"https://acme-corp.atlassian.net/jira/software/projects/PROJ/issues/PROJ-123":                                 "jira:PROJ-123",
		"https://acme.atlassian.net/jira/software/c/projects/PROJ/issues/proj-42?filter=all":                          "jira:PROJ-42",
		"https://acme.atlassian.net/jira/core/projects/PROJ/issues/PROJ-123#comment-1":                                "jira:PROJ-123",
		"https://acme.atlassian.net/jira/software/c/projects/PROJ/boards/42?selectedIssue=PROJ-9":                     "jira:PROJ-9",
		"https://acme.atlassian.net/jira/software/projects/PROJ/boards/42/backlog?sprint=1&selectedIssue=proj-10#top": "jira:PROJ-10",
		"https://acme.atlassian.net/jira/software/projects/PROJ/issues/?selectedIssue=PROJ-11":                        "jira:PROJ-11",
		"https://acme.atlassian.net/jira/software/projects/PROJ/issues/PROJ-1?selectedIssue=PROJ-2":                   "jira:PROJ-2",
		"https://acme.atlassian.net/browse/PROJ-123x":                                                                 "",
		"https://acme.atlassian.net/wiki/spaces/ENG/pages/123":                                                        "",
		"https://acme.atlassian.net/jira/your-work":                                                                   "",
		"https://acme.atlassian.net/jira/software/c/projects/PROJ/boards/42":                                          "",
		"https://acme.atlassian.net/jira/software/c/projects/PROJ/boards/42?selectedIssue=PROJ-9x":                    "",
		"https://atlassian.net/browse/PROJ-123":                                                                       "",
		"https://linear.app/acme/issue/ENG-123/fix-auth":                                                              "",
		"linear:ENG-123": "",
		"PROJ":           "",
		"PROJ-":          "",
		"123":            "",
		"acme/api#7":     "",
		"":               "",
	} {
		got, err := parse(in)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("parse(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestTargetsMatchParse(t *testing.T) {
	var d struct {
		Targets []string `yaml:"targets"`
	}
	if err := yaml.Unmarshal(describe, &d); err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{
		"PROJ-123", "proj-123", "MY_PROJ-7", "jira:PROJ-123", "Jira:proj-7",
		"https://acme.atlassian.net/browse/PROJ-123",
		"https://acme.atlassian.net/browse/PROJ-123?focusedCommentId=99#comment-99",
		"https://acme.atlassian.net/jira/software/c/projects/PROJ/issues/PROJ-123",
		"https://acme.atlassian.net/jira/software/c/projects/PROJ/boards/42?selectedIssue=PROJ-9",
		"https://acme.atlassian.net/jira/software/projects/PROJ/issues/?selectedIssue=PROJ-11",
		"https://acme.atlassian.net/browse/PROJ-123x",
		"https://acme.atlassian.net/wiki/spaces/ENG/pages/123",
		"https://acme.atlassian.net/jira/your-work",
		"https://acme.atlassian.net/jira/software/c/projects/PROJ/boards/42?selectedIssue=PROJ-9x",
		"https://atlassian.net/browse/PROJ-123",
		"https://linear.app/acme/issue/ENG-123/fix-auth",
		"https://github.com/acme/api/pull/1",
		"linear:ENG-123", "PROJ", "123", "acme/api#7",
	} {
		claimed := false
		for _, p := range d.Targets {
			if regexp.MustCompile(p).MatchString(in) {
				claimed = true
			}
		}
		_, err := parse(in)
		if claimed != (err == nil) {
			t.Errorf("%q: claimed by targets %v, parsed %v", in, claimed, err == nil)
		}
	}
}

func TestParseEmail(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
		want   string
	}{
		{
			name:   "authenticated status",
			status: "✓ Authenticated\n  Site: acme.atlassian.net\n  Email: Alice@Acme.Example\n  Authentication Type: oauth_global\n",
			want:   "alice@acme.example",
		},
		{
			name:   "missing email",
			status: "✗ Not authenticated\n",
			want:   "",
		},
		{
			name:   "blank email",
			status: "  Email:   \n",
			want:   "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseEmail(tc.status)
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Errorf("parseEmail() = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
