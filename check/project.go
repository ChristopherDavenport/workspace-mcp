package check

import (
	"fmt"
	"strings"

	"github.com/ChristopherDavenport/agentecosystem/project"
)

// NotRestoredReason is why a project's check that restores nothing is not definitive.
const NotRestoredReason = "restores nothing: the files it runs against are the working tree's"

// FromProject is the Check a project's workspace.md names. Its plan is the file's plan
// with the services moved to Check.Services (a plan in a config names none); its origin
// names the file; and a check with no restore patterns is never definitive.
func FromProject(n project.Named) Check {
	plan := n.Check.Plan(n.Dir)
	svcs := plan.Services
	plan.Services = nil
	desc := one(n.Check.Description)
	if len(desc) > maxDescription {
		desc = strings.ToValidUTF8(desc[:maxDescription], "")
	}
	file := one(n.File.Path)
	if file == "" {
		file = project.FileName
	}
	ck := Check{
		Plan: plan, Description: desc, Reader: n.Check.Reader, Services: svcs,
		Origin:  fmt.Sprintf("from %s", file),
		Project: file, ProjectHash: n.File.Hash,
	}
	if !n.Check.Definitive() {
		ck.NotDefinitive = NotRestoredReason
		ck.Origin += "; not definitive: " + NotRestoredReason
	}
	return ck
}
