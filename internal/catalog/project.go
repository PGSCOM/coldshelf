package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
)

// Project groups folders on one or more drives (its roots) that belong to one
// body of work. It is catalog metadata only: creating, changing or deleting a
// project never touches files.
type Project struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Tags        []string      `json:"tags"`
	StartedOn   string        `json:"started_on,omitempty"`
	EndedOn     string        `json:"ended_on,omitempty"`
	MinCopies   int           `json:"min_copies"`
	CreatedAt   time.Time     `json:"created_at"`
	UpdatedAt   time.Time     `json:"updated_at"`
	Roots       []ProjectRoot `json:"roots"`
}

// ProjectRoot is a folder of a drive in a project. Path is catalog-relative
// with '/' separators; "" is the whole drive.
type ProjectRoot struct {
	Drive DriveRef `json:"drive"`
	Path  string   `json:"path"`
	Role  string   `json:"role"`
}

// NewProject is the input of CreateProject. MinCopies 0 means the default, 2.
type NewProject struct {
	Name        string
	Description string
	Tags        []string
	StartedOn   string
	EndedOn     string
	MinCopies   int
}

// ProjectRoles are the accepted root roles. master is the working original.
var ProjectRoles = []string{"master", "copy", "export", "reference"}

// ErrProjectNotFound reports an unknown project name or ID.
var ErrProjectNotFound = errors.New("project not found")

// CreateProject stores a project without roots.
func (c *Catalog) CreateProject(ctx context.Context, input NewProject) (Project, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return Project{}, errors.New("project name cannot be empty")
	}
	if input.MinCopies == 0 {
		input.MinCopies = 2
	}
	if input.MinCopies < 1 {
		return Project{}, errors.New("min copies must be at least 1")
	}
	started, err := projectDate("started", input.StartedOn)
	if err != nil {
		return Project{}, err
	}
	ended, err := projectDate("ended", input.EndedOn)
	if err != nil {
		return Project{}, err
	}
	if started.Valid && ended.Valid && ended.String < started.String {
		return Project{}, fmt.Errorf("ended %s is before started %s", ended.String, started.String)
	}
	tags, err := encodeTags(input.Tags)
	if err != nil {
		return Project{}, err
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		return Project{}, fmt.Errorf("generate project id: %w", err)
	}
	id := "prj_" + hex.EncodeToString(raw)
	now := time.Now().Unix()
	_, err = c.db.ExecContext(ctx, `INSERT INTO projects
		(id, name, description, tags, started_on, ended_on, min_copies, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?)`, id, name, strings.TrimSpace(input.Description), tags,
		started, ended, input.MinCopies, now, now)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return Project{}, fmt.Errorf("a project named %q already exists", name)
		}
		return Project{}, fmt.Errorf("create project: %w", err)
	}
	return c.ResolveProject(ctx, id)
}

// projectDate validates an optional YYYY-MM-DD date; "" is NULL.
func projectDate(what, value string) (sql.NullString, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return sql.NullString{}, nil
	}
	if _, err := time.Parse(time.DateOnly, value); err != nil {
		return sql.NullString{}, fmt.Errorf("%s date %q is not YYYY-MM-DD", what, value)
	}
	return sql.NullString{String: value, Valid: true}, nil
}

const projectSelect = `SELECT id, name, description, tags, COALESCE(started_on, ''),
	COALESCE(ended_on, ''), min_copies, created_at, updated_at FROM projects`

// ListProjects returns every project with its roots, by name.
func (c *Catalog) ListProjects(ctx context.Context) ([]Project, error) {
	rows, err := c.db.QueryContext(ctx, projectSelect+` ORDER BY name COLLATE NOCASE`)
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	out := make([]Project, 0)
	index := map[string]int{}
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		index[project.ID] = len(out)
		out = append(out, project)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	roots, err := c.projectRoots(ctx, "")
	if err != nil {
		return nil, err
	}
	for projectID, items := range roots {
		out[index[projectID]].Roots = items
	}
	return out, nil
}

// ResolveProject finds a project by ID or by name (case-insensitive).
func (c *Catalog) ResolveProject(ctx context.Context, idOrName string) (Project, error) {
	project, err := scanProject(c.db.QueryRowContext(ctx, projectSelect+` WHERE id=? OR name=? LIMIT 1`, idOrName, idOrName))
	if err != nil {
		return Project{}, err
	}
	roots, err := c.projectRoots(ctx, project.ID)
	if err != nil {
		return Project{}, err
	}
	if items, ok := roots[project.ID]; ok {
		project.Roots = items
	}
	return project, nil
}

func scanProject(row rowScanner) (Project, error) {
	var p Project
	var tags string
	var created, updated int64
	if err := row.Scan(&p.ID, &p.Name, &p.Description, &tags, &p.StartedOn, &p.EndedOn,
		&p.MinCopies, &created, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Project{}, ErrProjectNotFound
		}
		return Project{}, fmt.Errorf("read project: %w", err)
	}
	if err := json.Unmarshal([]byte(tags), &p.Tags); err != nil || p.Tags == nil {
		p.Tags = []string{}
	}
	p.CreatedAt = time.Unix(created, 0).UTC()
	p.UpdatedAt = time.Unix(updated, 0).UTC()
	p.Roots = []ProjectRoot{}
	return p, nil
}

// projectRoots returns the roots of one project, or of all when projectID is
// "", keyed by project, ordered by drive name and path.
func (c *Catalog) projectRoots(ctx context.Context, projectID string) (map[string][]ProjectRoot, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT r.project_id, d.id, d.name, r.path, r.role
		FROM project_roots r JOIN drives d ON d.id = r.drive_id
		WHERE ? = '' OR r.project_id = ?
		ORDER BY d.name COLLATE NOCASE, r.path`, projectID, projectID)
	if err != nil {
		return nil, fmt.Errorf("list project roots: %w", err)
	}
	defer rows.Close()
	out := map[string][]ProjectRoot{}
	for rows.Next() {
		var id string
		var root ProjectRoot
		if err := rows.Scan(&id, &root.Drive.ID, &root.Drive.Name, &root.Path, &root.Role); err != nil {
			return nil, fmt.Errorf("read project root: %w", err)
		}
		out[id] = append(out[id], root)
	}
	return out, rows.Err()
}

// NormalizeRootPath turns a user-given folder into a catalog path: '/'
// separators, cleaned like path.Clean ("./a", "a//b", "a/./b", trailing
// slashes), no leading slash; "", "/" and "." are the whole drive. A ".."
// element is refused: catalog paths never leave the drive's scan root.
func NormalizeRootPath(root string) (string, error) {
	slashed := strings.ReplaceAll(strings.TrimSpace(root), `\`, "/")
	for _, element := range strings.Split(slashed, "/") {
		if element == ".." {
			return "", fmt.Errorf("root path %q must not contain \"..\"", root)
		}
	}
	return strings.TrimPrefix(path.Clean("/"+slashed), "/"), nil
}

// AddProjectRoot adds a folder of a drive to a project. found reports whether
// the path exists in the drive's latest snapshot (a root may be added before
// the drive is scanned, so a missing path is not an error).
func (c *Catalog) AddProjectRoot(ctx context.Context, projectID, driveID, path, role string) (found bool, err error) {
	if role == "" {
		role = "master"
	}
	if !validRole(role) {
		return false, fmt.Errorf("role %q is not one of %s", role, strings.Join(ProjectRoles, ", "))
	}
	path, err = NormalizeRootPath(path)
	if err != nil {
		return false, err
	}
	_, err = c.db.ExecContext(ctx, `INSERT INTO project_roots(project_id, drive_id, path, role) VALUES(?,?,?,?)`,
		projectID, driveID, path, role)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return false, fmt.Errorf("%q on that drive is already a root of the project", displayRoot(path))
		}
		return false, fmt.Errorf("add project root: %w", err)
	}
	if _, err := c.db.ExecContext(ctx, `UPDATE projects SET updated_at=? WHERE id=?`, time.Now().Unix(), projectID); err != nil {
		return false, fmt.Errorf("touch project: %w", err)
	}
	if path == "" {
		return true, nil
	}
	err = c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drives d JOIN entries e
		ON e.snapshot_id = d.latest_snapshot_id AND (e.path = ?1 OR (e.path >= ?1 || '/' AND e.path < ?1 || '0'))
		WHERE d.id = ?2)`, path, driveID).Scan(&found)
	return found, err
}

func validRole(role string) bool {
	for _, item := range ProjectRoles {
		if item == role {
			return true
		}
	}
	return false
}

func displayRoot(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

// RemoveProjectRoot removes one root. It touches no files.
func (c *Catalog) RemoveProjectRoot(ctx context.Context, projectID, driveID, root string) error {
	root, err := NormalizeRootPath(root)
	if err != nil {
		return err
	}
	result, err := c.db.ExecContext(ctx, `DELETE FROM project_roots WHERE project_id=? AND drive_id=? AND path=?`,
		projectID, driveID, root)
	if err != nil {
		return fmt.Errorf("remove project root: %w", err)
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return fmt.Errorf("%q on that drive is not a root of the project", displayRoot(root))
	}
	_, err = c.db.ExecContext(ctx, `UPDATE projects SET updated_at=? WHERE id=?`, time.Now().Unix(), projectID)
	return err
}

// DeleteProject deletes a project and (by cascade) its roots from the
// catalog. It touches no files.
func (c *Catalog) DeleteProject(ctx context.Context, projectID string) error {
	result, err := c.db.ExecContext(ctx, `DELETE FROM projects WHERE id=?`, projectID)
	if err != nil {
		return fmt.Errorf("delete project: %w", err)
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return ErrProjectNotFound
	}
	return nil
}

// underRoot is the SQL condition "entry e lies at or below root r". The
// range on path uses the (snapshot_id, path) index; its upper bound for the
// whole drive is an empty BLOB, which SQLite sorts after every TEXT value
// (so no file name, valid UTF-8 or not, falls outside it). The last test
// drops siblings such as "a-b" or "a.b" that sort inside ["a", "a0").
const underRoot = `(e.path >= r.path
	AND e.path < CASE WHEN r.path = '' THEN x'' ELSE r.path || '0' END
	AND (r.path = '' OR e.path = r.path OR substr(e.path, 1, length(r.path) + 1) = r.path || '/'))`

// projectCTE extends the redundancy report's scope (latest snapshots with
// their physical unit and retirement, and the copies verification found
// damaged) with the project's roots and the files under them, so a project
// counts copies exactly as `coldshelf redundancy` does: per physical disk,
// never on a retired drive, never a damaged copy, sha256 only.
func (c *Catalog) projectCTE(ctx context.Context, projectID string) (string, []any, error) {
	units, _, err := c.physicalUnits(ctx, "")
	if err != nil {
		return "", nil, err
	}
	cte, args := redundancyScope{units: units}.cte()
	return cte + `, roots AS (
		SELECT drive_id, path FROM project_roots WHERE project_id = ?
	), files AS (
		SELECT DISTINCT l.drive_id, e.path, e.hash, e.size
		FROM roots r JOIN latest l ON l.drive_id = r.drive_id
		JOIN entries e ON e.snapshot_id = l.snapshot_id AND e.kind = 'file' AND ` + underRoot + `
	)`, append(args, projectID), nil
}

// ContentTotals counts distinct contents (sha256 + size), the project files
// holding them and their bytes (each content once).
type ContentTotals struct {
	Contents int64 `json:"contents"`
	Files    int64 `json:"files"`
	Bytes    int64 `json:"bytes"`
}

// RootReport is one project root in the drive's latest snapshot. Scanned is
// false when the drive has no complete snapshot yet.
type RootReport struct {
	ProjectRoot
	Scanned  bool       `json:"scanned"`
	Total    FileTotals `json:"total"`
	Unhashed FileTotals `json:"unhashed"`
	Damaged  int64      `json:"damaged"`
}

// UnderCopiedContent is a project content with fewer valid copies than the
// project's min_copies. Path is one project file holding it.
type UnderCopiedContent struct {
	Hash   string   `json:"hash"`
	Size   int64    `json:"size"`
	Copies int      `json:"copies"`
	Drive  DriveRef `json:"drive"`
	Path   string   `json:"path"`
}

// ProjectCopies counts valid copies, on distinct drives anywhere in the
// catalog, of each content of the project. ByCopies[i] holds the contents
// with i copies; the last bucket holds 3 or more.
type ProjectCopies struct {
	Contents     int64                `json:"contents"`
	LowestCopies *int                 `json:"lowest_copies,omitempty"`
	UnderMin     ContentTotals        `json:"under_min_copies"`
	ByCopies     [4]ContentTotals     `json:"by_copies"`
	Under        []UnderCopiedContent `json:"under"` // largest first, up to the limit
}

// DriveIntegrity is the latest verification of a drive holding a root.
// Current is true when that run checked the drive's latest snapshot.
type DriveIntegrity struct {
	Drive      DriveRef   `json:"drive"`
	Retired    bool       `json:"retired,omitempty"`
	Scanned    bool       `json:"scanned"`
	LastVerify *VerifyRun `json:"last_verify,omitempty"`
	Current    bool       `json:"current"`
}

// ProjectProblem is a project file that verification found not intact.
type ProjectProblem struct {
	Drive   DriveRef `json:"drive"`
	Path    string   `json:"path"`
	Outcome string   `json:"outcome"`
}

// ProjectReport is a project's size, copies and integrity. Totals count each
// file once even when roots overlap.
type ProjectReport struct {
	Project
	RootReports []RootReport     `json:"root_reports"`
	Total       FileTotals       `json:"total"`
	Unhashed    FileTotals       `json:"unhashed"`
	Damaged     int64            `json:"damaged"`
	Copies      ProjectCopies    `json:"copies"`
	Drives      []DriveIntegrity `json:"drives"`
	Problems    []ProjectProblem `json:"problems"` // up to the limit
}

// Default and maximum length of the report's lists.
const (
	DefaultProjectListLimit = 50
	MaxProjectListLimit     = 10000
)

// ProjectReport computes a project's report. Only full SHA-256 contents
// count as copies; other files are unhashed, never safe.
func (c *Catalog) ProjectReport(ctx context.Context, idOrName string, limit int) (ProjectReport, error) {
	if limit <= 0 || limit > MaxProjectListLimit {
		limit = DefaultProjectListLimit
	}
	project, err := c.ResolveProject(ctx, idOrName)
	if err != nil {
		return ProjectReport{}, err
	}
	report := ProjectReport{Project: project, RootReports: []RootReport{}, Drives: []DriveIntegrity{},
		Problems: []ProjectProblem{}, Copies: ProjectCopies{Under: []UnderCopiedContent{}}}
	names := map[string]string{}
	for _, root := range project.Roots {
		names[root.Drive.ID] = root.Drive.Name
	}
	cte, args, err := c.projectCTE(ctx, project.ID)
	if err != nil {
		return ProjectReport{}, err
	}
	if err := c.projectRootReports(ctx, cte, args, &report); err != nil {
		return ProjectReport{}, err
	}
	if err := c.projectTotals(ctx, cte, args, &report); err != nil {
		return ProjectReport{}, err
	}
	if err := c.projectCopies(ctx, cte, args, &report, names, limit); err != nil {
		return ProjectReport{}, err
	}
	if err := c.projectIntegrity(ctx, cte, args, &report, names, limit); err != nil {
		return ProjectReport{}, err
	}
	return report, nil
}

func (c *Catalog) projectRootReports(ctx context.Context, cte string, args []any, report *ProjectReport) error {
	rows, err := c.db.QueryContext(ctx, cte+`
		SELECT r.drive_id, r.path, COUNT(e.id), COALESCE(SUM(e.size), 0),
			COALESCE(SUM(CASE WHEN substr(e.hash, 1, 7) <> 'sha256:' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN substr(e.hash, 1, 7) <> 'sha256:' THEN e.size ELSE 0 END), 0),
			COUNT(b.path)
		FROM roots r JOIN latest l ON l.drive_id = r.drive_id
		LEFT JOIN entries e ON e.snapshot_id = l.snapshot_id AND e.kind = 'file' AND `+underRoot+`
		LEFT JOIN bad b ON b.drive_id = r.drive_id AND b.path = e.path
		GROUP BY r.drive_id, r.path`, args...)
	if err != nil {
		return fmt.Errorf("measure project roots: %w", err)
	}
	defer rows.Close()
	type key struct{ drive, path string }
	scanned := map[key]RootReport{}
	for rows.Next() {
		var k key
		var item RootReport
		if err := rows.Scan(&k.drive, &k.path, &item.Total.Files, &item.Total.Bytes,
			&item.Unhashed.Files, &item.Unhashed.Bytes, &item.Damaged); err != nil {
			return fmt.Errorf("read project root totals: %w", err)
		}
		scanned[k] = item
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, root := range report.Roots {
		item, ok := scanned[key{root.Drive.ID, root.Path}]
		item.ProjectRoot = root
		item.Scanned = ok
		report.RootReports = append(report.RootReports, item)
	}
	return nil
}

func (c *Catalog) projectTotals(ctx context.Context, cte string, args []any, report *ProjectReport) error {
	err := c.db.QueryRowContext(ctx, cte+`
		SELECT COUNT(*), COALESCE(SUM(f.size), 0),
			COALESCE(SUM(CASE WHEN substr(f.hash, 1, 7) <> 'sha256:' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN substr(f.hash, 1, 7) <> 'sha256:' THEN f.size ELSE 0 END), 0),
			COUNT(b.path)
		FROM files f LEFT JOIN bad b ON b.drive_id = f.drive_id AND b.path = f.path`, args...).
		Scan(&report.Total.Files, &report.Total.Bytes, &report.Unhashed.Files, &report.Unhashed.Bytes, &report.Damaged)
	if err != nil {
		return fmt.Errorf("measure project: %w", err)
	}
	return nil
}

// projectCopies streams the project's distinct contents with their number of
// valid copies on distinct physical disks anywhere in the catalog (two copies
// on one disk count once), and keeps only the largest under-copied ones.
func (c *Catalog) projectCopies(ctx context.Context, cte string, args []any, report *ProjectReport, names map[string]string, limit int) error {
	// With exactly one min() aggregate, SQLite takes the bare drive_id
	// column from the row holding MIN(path).
	rows, err := c.db.QueryContext(ctx, cte+`, contents AS (
			SELECT hash, size, COUNT(*) AS n, MIN(path) AS path, drive_id
			FROM files WHERE substr(hash, 1, 7) = 'sha256:' GROUP BY hash, size
		)
		SELECT k.hash, k.size, k.n, k.path, k.drive_id,
			(SELECT COUNT(DISTINCT l.unit) FROM entries e
			JOIN latest l ON l.snapshot_id = e.snapshot_id
			LEFT JOIN bad b ON b.drive_id = l.drive_id AND b.path = e.path
			WHERE e.hash = k.hash AND e.size = k.size AND e.hash <> '' AND e.kind = 'file' AND `+counted+`)
		FROM contents k`, args...)
	if err != nil {
		return fmt.Errorf("count project copies: %w", err)
	}
	defer rows.Close()
	copies := &report.Copies
	under := []UnderCopiedContent{}
	for rows.Next() {
		var item UnderCopiedContent
		var files int64
		if err := rows.Scan(&item.Hash, &item.Size, &files, &item.Path, &item.Drive.ID, &item.Copies); err != nil {
			return fmt.Errorf("read project copies: %w", err)
		}
		copies.Contents++
		if copies.LowestCopies == nil || item.Copies < *copies.LowestCopies {
			lowest := item.Copies
			copies.LowestCopies = &lowest
		}
		bucket := &copies.ByCopies[min(item.Copies, len(copies.ByCopies)-1)]
		bucket.Contents++
		bucket.Files += files
		bucket.Bytes += item.Size
		if item.Copies >= report.MinCopies {
			continue
		}
		copies.UnderMin.Contents++
		copies.UnderMin.Files += files
		copies.UnderMin.Bytes += item.Size
		item.Drive.Name = names[item.Drive.ID]
		under = append(under, item)
		if len(under) >= 4*limit {
			under = largestUnder(under, limit)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	copies.Under = largestUnder(under, limit)
	return nil
}

func largestUnder(items []UnderCopiedContent, limit int) []UnderCopiedContent {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Copies != items[j].Copies {
			return items[i].Copies < items[j].Copies
		}
		if items[i].Size != items[j].Size {
			return items[i].Size > items[j].Size
		}
		return items[i].Hash < items[j].Hash
	})
	return items[:min(len(items), limit)]
}

// projectIntegrity reports the latest verification of each drive holding a
// root, and the damaged files under the roots with the outcome of the newest
// run that reported them.
func (c *Catalog) projectIntegrity(ctx context.Context, cte string, args []any, report *ProjectReport, names map[string]string, limit int) error {
	seen := map[string]bool{}
	for _, root := range report.Roots {
		if seen[root.Drive.ID] {
			continue
		}
		seen[root.Drive.ID] = true
		drive, err := c.GetDrive(ctx, root.Drive.ID)
		if err != nil {
			return err
		}
		item := DriveIntegrity{Drive: root.Drive, Scanned: drive.LatestSnapshotID != nil}
		var retired sql.NullInt64
		if err := c.db.QueryRowContext(ctx, `SELECT retired_at FROM drive_policies WHERE drive_id=?`, drive.ID).Scan(&retired); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read drive policy: %w", err)
		}
		item.Retired = retired.Valid && retired.Int64 != 0
		runs, err := c.ListVerifyRuns(ctx, drive.ID, 1)
		if err != nil {
			return err
		}
		if len(runs) == 1 {
			item.LastVerify = &runs[0]
			item.Current = drive.LatestSnapshotID != nil && runs[0].SnapshotID == *drive.LatestSnapshotID
		}
		report.Drives = append(report.Drives, item)
	}

	rows, err := c.db.QueryContext(ctx, cte+`
		SELECT f.drive_id, f.path, (SELECT rs.outcome FROM verify_runs v
			JOIN verify_results rs ON rs.run_id = v.id AND rs.path = f.path
			WHERE v.drive_id = f.drive_id AND v.snapshot_id = l.snapshot_id ORDER BY v.id DESC LIMIT 1)
		FROM files f JOIN bad b ON b.drive_id = f.drive_id AND b.path = f.path
		JOIN latest l ON l.drive_id = f.drive_id
		ORDER BY f.drive_id, f.path LIMIT ?`, append(args, limit)...)
	if err != nil {
		return fmt.Errorf("list project problems: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item ProjectProblem
		if err := rows.Scan(&item.Drive.ID, &item.Path, &item.Outcome); err != nil {
			return fmt.Errorf("read project problem: %w", err)
		}
		item.Drive.Name = names[item.Drive.ID]
		report.Problems = append(report.Problems, item)
	}
	return rows.Err()
}

// SearchProject is Search limited to files at or below the project's roots
// in each drive's latest snapshot.
func (c *Catalog) SearchProject(ctx context.Context, query, projectID string, limit int) ([]SearchHit, error) {
	return c.search(ctx, query, ` AND EXISTS (SELECT 1 FROM project_roots r
		WHERE r.project_id = ? AND r.drive_id = d.id AND `+underRoot+`)`, []any{projectID}, limit)
}
