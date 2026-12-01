package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/server"
)

const projectUsage = `usage:
  coldshelf project create NAME [--description TEXT] [--tag T]... [--min-copies N] [--started YYYY-MM-DD] [--ended YYYY-MM-DD]
  coldshelf project list [--json]
  coldshelf project show NAME [--limit N] [--allow-unhashed] [--json]
  coldshelf project add-root NAME DRIVE PATH [--role master|copy|export|reference]
  coldshelf project remove-root NAME DRIVE PATH [--yes]
  coldshelf project delete NAME [--yes]`

type tagList []string

func (t *tagList) String() string     { return strings.Join(*t, ",") }
func (t *tagList) Set(v string) error { *t = append(*t, v); return nil }

type projectOptions struct {
	action, dbPath string
	args           []string // positional arguments after the action
	input          catalog.NewProject
	role           string
	limit          int
	json, yes      bool
	allowUnhashed  bool
}

// parseProjectOptions parses "project ACTION ARGS... FLAGS". Each action
// takes a fixed number of positional arguments.
func parseProjectOptions(args []string, stderr io.Writer) (projectOptions, error) {
	if len(args) == 0 {
		return projectOptions{}, errors.New(projectUsage)
	}
	arity := map[string]int{"create": 1, "list": 0, "show": 1, "add-root": 3, "remove-root": 3, "delete": 1}
	want, ok := arity[args[0]]
	if !ok {
		return projectOptions{}, fmt.Errorf("unknown project action %q\n%s", args[0], projectUsage)
	}
	defaults, _ := server.DefaultCatalogPath()
	flags := flag.NewFlagSet("project "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	options := projectOptions{action: args[0]}
	var tags tagList
	flags.StringVar(&options.dbPath, "db", defaults, "catalog database path")
	flags.StringVar(&options.input.Description, "description", "", "project description (create)")
	flags.Var(&tags, "tag", "project tag, repeatable (create)")
	flags.IntVar(&options.input.MinCopies, "min-copies", 2, "copies each file should have on distinct drives (create)")
	flags.StringVar(&options.input.StartedOn, "started", "", "start date YYYY-MM-DD (create)")
	flags.StringVar(&options.input.EndedOn, "ended", "", "end date YYYY-MM-DD (create)")
	flags.StringVar(&options.role, "role", "master", "root role: master, copy, export or reference (add-root)")
	flags.IntVar(&options.limit, "limit", catalog.DefaultProjectListLimit, "maximum under-copied files and problems listed (show)")
	flags.BoolVar(&options.json, "json", false, "print machine-readable JSON (list, show)")
	flags.BoolVar(&options.yes, "yes", false, "really remove (remove-root, delete)")
	flags.BoolVar(&options.allowUnhashed, "allow-unhashed", false, "exit 0 even if some files have no full SHA-256 (show)")
	if err := flags.Parse(interspersed(args[1:], "json", "yes", "allow-unhashed")); err != nil {
		return projectOptions{}, err
	}
	if flags.NArg() != want {
		return projectOptions{}, errors.New(projectUsage)
	}
	if options.input.MinCopies < 1 {
		return projectOptions{}, errors.New("--min-copies must be at least 1")
	}
	if options.limit < 1 || options.limit > catalog.MaxProjectListLimit {
		return projectOptions{}, fmt.Errorf("--limit must be between 1 and %d", catalog.MaxProjectListLimit)
	}
	options.args = flags.Args()
	options.input.Tags = tags
	if options.action == "create" {
		options.input.Name = options.args[0]
	}
	return options, nil
}

// projectCommand manages projects: catalog metadata grouping folders of one
// or more drives. No action touches files on any drive.
func projectCommand(args []string, stdout, stderr io.Writer) error {
	options, err := parseProjectOptions(args, stderr)
	if err != nil {
		return err
	}
	c, err := catalog.Open(options.dbPath)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx := context.Background()
	switch options.action {
	case "create":
		project, err := c.CreateProject(ctx, options.input)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Created project %s (%s). Add folders with: coldshelf project add-root %q DRIVE PATH\n", project.Name, project.ID, project.Name)
		return nil
	case "list":
		return listProjects(ctx, c, options, stdout)
	}
	project, err := c.ResolveProject(ctx, options.args[0])
	if err != nil {
		return fmt.Errorf("%w: %q", err, options.args[0])
	}
	switch options.action {
	case "show":
		return showProject(ctx, c, project, options, stdout)
	case "delete":
		if !options.yes {
			fmt.Fprintf(stdout, "Would delete project %s and its %d root(s) from the catalog. No files are touched. Rerun with --yes.\n", project.Name, len(project.Roots))
			return nil
		}
		if err := c.DeleteProject(ctx, project.ID); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Deleted project %s from the catalog. No files were touched.\n", project.Name)
		return nil
	}
	drive, err := c.ResolveDrive(ctx, options.args[1])
	if err != nil {
		return fmt.Errorf("%w: %q", err, options.args[1])
	}
	root, err := catalog.NormalizeRootPath(options.args[2])
	if err != nil {
		return err
	}
	where := drive.Name + ":/" + root
	if options.action == "add-root" {
		found, err := c.AddProjectRoot(ctx, project.ID, drive.ID, root, options.role)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Added %s to %s as %s.\n", where, project.Name, options.role)
		if !found {
			fmt.Fprintf(stdout, "Warning: %s is not in the drive's latest snapshot (not scanned yet, or a typo). Paths are relative to the drive's scan root.\n", where)
		}
		return nil
	}
	if !options.yes { // remove-root
		fmt.Fprintf(stdout, "Would remove %s from %s. No files are touched. Rerun with --yes.\n", where, project.Name)
		return nil
	}
	if err := c.RemoveProjectRoot(ctx, project.ID, drive.ID, root); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Removed %s from %s. No files were touched.\n", where, project.Name)
	return nil
}

func listProjects(ctx context.Context, c *catalog.Catalog, options projectOptions, stdout io.Writer) error {
	projects, err := c.ListProjects(ctx)
	if err != nil {
		return err
	}
	if options.json {
		return json.NewEncoder(stdout).Encode(projects)
	}
	for _, project := range projects {
		drives := map[string]bool{}
		for _, root := range project.Roots {
			drives[root.Drive.ID] = true
		}
		fmt.Fprintf(stdout, "%s\t%s\t%d roots on %d drives\t%s\n", project.ID, project.Name, len(project.Roots), len(drives), strings.Join(project.Tags, ", "))
	}
	if len(projects) == 0 {
		fmt.Fprintln(stdout, "No projects. Create one with: coldshelf project create NAME")
	}
	return nil
}

// showProject prints the report and exits 2 when the project is not proven
// safe: files below min copies, damaged files, nothing hashed, or (unless
// --allow-unhashed) files without a full SHA-256.
func showProject(ctx context.Context, c *catalog.Catalog, project catalog.Project, options projectOptions, stdout io.Writer) error {
	report, err := c.ProjectReport(ctx, project.ID, options.limit)
	if err != nil {
		return err
	}
	if options.json {
		if err := json.NewEncoder(stdout).Encode(report); err != nil {
			return err
		}
	} else {
		printProject(stdout, report)
	}
	var problems []string
	for _, root := range report.RootReports {
		where := root.Drive.Name + ":/" + root.Path
		if !root.Scanned {
			problems = append(problems, where+" is on a drive never scanned")
		} else if root.Total.Files == 0 {
			problems = append(problems, where+" matches no file in the latest snapshot")
		}
	}
	if n := report.Copies.UnderMin.Contents; n > 0 {
		problems = append(problems, fmt.Sprintf("%d contents below %d copies", n, report.MinCopies))
	}
	if report.Damaged > 0 {
		problems = append(problems, fmt.Sprintf("%d damaged files", report.Damaged))
	}
	if report.Copies.Contents == 0 {
		problems = append(problems, "no file with a full SHA-256 under its roots: nothing can be proven")
	} else if report.Unhashed.Files > 0 && !options.allowUnhashed {
		problems = append(problems, fmt.Sprintf("%d files without a full SHA-256 (use --allow-unhashed to accept)", report.Unhashed.Files))
	}
	if len(problems) > 0 {
		return problemsFoundError{fmt.Sprintf("project %s: %s", report.Name, strings.Join(problems, "; "))}
	}
	return nil
}

func printProject(w io.Writer, r catalog.ProjectReport) {
	fmt.Fprintf(w, "%s (%s)\n", r.Name, r.ID)
	if r.Description != "" {
		fmt.Fprintf(w, "  %s\n", r.Description)
	}
	meta := []string{fmt.Sprintf("min copies %d", r.MinCopies)}
	switch {
	case r.StartedOn != "" && r.EndedOn != "":
		meta = append(meta, r.StartedOn+" to "+r.EndedOn)
	case r.StartedOn != "":
		meta = append(meta, "since "+r.StartedOn)
	case r.EndedOn != "":
		meta = append(meta, "until "+r.EndedOn)
	}
	if len(r.Tags) > 0 {
		meta = append(meta, "tags "+strings.Join(r.Tags, ", "))
	}
	fmt.Fprintf(w, "  %s\n\nRoots\n", strings.Join(meta, " · "))
	if len(r.RootReports) == 0 {
		fmt.Fprintln(w, "  none yet: coldshelf project add-root NAME DRIVE PATH")
	}
	for _, root := range r.RootReports {
		line := fmt.Sprintf("  %-9s %s:/%s", root.Role, root.Drive.Name, root.Path)
		if !root.Scanned {
			fmt.Fprintf(w, "%s\tdrive not scanned yet\n", line)
			continue
		}
		if root.Total.Files == 0 {
			fmt.Fprintf(w, "%s\tno files: not in the latest snapshot (typo? paths are case-sensitive)\n", line)
			continue
		}
		fmt.Fprintf(w, "%s\t%d files, %s, %d unhashed, %d damaged\n", line, root.Total.Files, humanBytes(root.Total.Bytes), root.Unhashed.Files, root.Damaged)
	}
	fmt.Fprintf(w, "\nTotal: %d files, %s (each file once)\n", r.Total.Files, humanBytes(r.Total.Bytes))
	if r.Unhashed.Files > 0 {
		fmt.Fprintf(w, "  %d files (%s) have no full SHA-256: they cannot be verified or counted as copies\n", r.Unhashed.Files, humanBytes(r.Unhashed.Bytes))
	}

	cp := r.Copies
	fmt.Fprintf(w, "\nCopies (valid copies on distinct drives, anywhere in the catalog)\n")
	if cp.Contents == 0 {
		fmt.Fprintln(w, "  no hashed contents")
	} else {
		fmt.Fprintf(w, "  %d distinct contents, fewest copies %d\n", cp.Contents, *cp.LowestCopies)
		for copies, bucket := range cp.ByCopies {
			if bucket.Contents == 0 {
				continue
			}
			label := fmt.Sprintf("%d", copies)
			if copies == len(cp.ByCopies)-1 {
				label += "+"
			}
			fmt.Fprintf(w, "  %3s copies: %d contents, %s\n", label, bucket.Contents, humanBytes(bucket.Bytes))
		}
		fmt.Fprintf(w, "  below %d copies: %d contents (%d files, %s)\n", r.MinCopies, cp.UnderMin.Contents, cp.UnderMin.Files, humanBytes(cp.UnderMin.Bytes))
		for _, item := range cp.Under {
			fmt.Fprintf(w, "    %d  %s\t%s:/%s\n", item.Copies, humanBytes(item.Size), item.Drive.Name, item.Path)
		}
		if int64(len(cp.Under)) < cp.UnderMin.Contents {
			fmt.Fprintf(w, "    ... %d more (--limit)\n", cp.UnderMin.Contents-int64(len(cp.Under)))
		}
	}

	fmt.Fprintf(w, "\nIntegrity\n")
	for _, item := range r.Drives {
		state := "never verified"
		if run := item.LastVerify; run != nil {
			state = fmt.Sprintf("last verify %s %s: %d OK, %d problems, %d unhashed", run.Status,
				run.UpdatedAt.Format("2006-01-02"), run.FilesOK, run.Problems(), run.FilesUnhashed)
			if !item.Current {
				state += " (against an older snapshot)"
			}
		}
		if !item.Scanned {
			state = "not scanned"
		}
		if item.Retired {
			state += " · retired, its copies do not count"
		}
		fmt.Fprintf(w, "  %s\t%s\n", item.Drive.Name, state)
	}
	if r.Damaged > 0 {
		fmt.Fprintf(w, "  %d damaged files under the roots:\n", r.Damaged)
		for _, item := range r.Problems {
			fmt.Fprintf(w, "    %-10s %s:/%s\n", item.Outcome, item.Drive.Name, item.Path)
		}
	}
}
