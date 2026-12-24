// Command kelpie-jira is kelpie's Jira integration, registered in kelpie's
// config as providers: { jira: { command: [kelpie-jira] } }.
//
// It imports nothing from kelpie's internal packages: everything kelpie needs
// crosses as YAML and text on stdout, so it can move to its own repo as is.
// kelpie polls Jira itself with acli using the sources describe prints; this
// binary only runs when kelpie starts and at kelpie watch.
package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/alecthomas/kong"
)

//go:embed describe.yaml
var describe []byte

type CLI struct {
	Describe DescribeCmd `cmd:"" help:"Print the sources, defs, branch and target patterns kelpie needs, as YAML."`
	Subject  SubjectCmd  `cmd:"" help:"Print the subject of each Jira issue key or URL, one per line."`
	Me       MeCmd       `cmd:"" help:"Print the email acli acts as."`
}

func main() {
	var cli CLI
	kctx := kong.Parse(&cli,
		kong.Name("kelpie-jira"),
		kong.Description("Jira integration for kelpie. kelpie runs it; people rarely need to."),
		kong.BindTo(context.Background(), (*context.Context)(nil)),
	)
	if err := kctx.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type DescribeCmd struct{}

func (DescribeCmd) Run() error {
	_, err := os.Stdout.Write(describe)
	return err
}

type SubjectCmd struct {
	Targets []string `arg:"" help:"Issue key like PROJ-123, its subject jira:PROJ-123, or its Jira Cloud URL."`
}

func (c *SubjectCmd) Run() error {
	for _, t := range c.Targets {
		s, err := parse(t)
		if err != nil {
			return err
		}
		fmt.Println(s)
	}
	return nil
}

type MeCmd struct{}

func (MeCmd) Run(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "acli", "jira", "auth", "status").Output()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && len(ee.Stderr) > 0 {
		return fmt.Errorf("acli jira auth status: %s", strings.TrimSpace(string(ee.Stderr)))
	} else if err != nil {
		return fmt.Errorf("acli jira auth status: %w", err)
	}
	email, err := parseEmail(string(out))
	if err != nil {
		return err
	}
	fmt.Println(email)
	return nil
}

func parseEmail(status string) (string, error) {
	for line := range strings.SplitSeq(status, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "Email:"); ok {
			if email := strings.ToLower(strings.TrimSpace(v)); email != "" {
				return email, nil
			}
		}
	}
	return "", errors.New("acli jira auth status: no Email line; run acli jira auth login")
}

var (
	browseURL        = regexp.MustCompile(`^https?://[A-Za-z0-9-]+\.atlassian\.net/browse/([A-Za-z][A-Za-z0-9_]*-\d+)(?:[/?#].*)?$`)
	projectIssueURL  = regexp.MustCompile(`^https?://[A-Za-z0-9-]+\.atlassian\.net/jira/(?:[^?#]*/)?issues/([A-Za-z][A-Za-z0-9_]*-\d+)(?:[/?#].*)?$`)
	selectedIssueURL = regexp.MustCompile(`^https?://[A-Za-z0-9-]+\.atlassian\.net/jira/[^#]*[?&]selectedIssue=([A-Za-z][A-Za-z0-9_]*-\d+)(?:[&#].*)?$`)
	issueID          = regexp.MustCompile(`^(?i:jira:)?([A-Za-z][A-Za-z0-9_]*-\d+)$`)
)

func parse(s string) (string, error) {
	s = strings.TrimSpace(s)
	for _, re := range []*regexp.Regexp{browseURL, selectedIssueURL, projectIssueURL, issueID} {
		if m := re.FindStringSubmatch(s); m != nil {
			return "jira:" + strings.ToUpper(m[1]), nil
		}
	}
	return "", fmt.Errorf("cannot parse %q: want a Jira issue key like PROJ-123, jira:PROJ-123, or a Jira Cloud issue URL", s)
}
