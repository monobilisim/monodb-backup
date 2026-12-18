package notify

import (
	"bytes"
	_ "embed"
	"fmt"
	"html/template"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/gomail.v2"

	"monodb-backup/config"
)

// The run report is the email sent when a backup run ends: how each database went, sizes,
// disk usage, the errors, and the run's log attached.

// DBResult is what a run did for one database.
type DBResult struct {
	Name         string
	DumpError    string   // why the dump failed; nothing of the database was backed up
	FailedTables []string // tables that could not be dumped, when backing up as tables
	TablesDumped int      // tables that were dumped, when backing up as tables
	Uploads      []Upload // one per upload target; none when backups stay local
	// Paths are the dump files on local disk. RecordDB reads their sizes, so it must be
	// called before they are removed.
	Paths []string
	// Bytes and Files are the size and number of the dump files. RecordDB fills them in
	// from Paths; a dump streamed to S3 sets them itself.
	Bytes int64
	Files int

	dir      string // local folder holding the dump files
	attempts int
}

// Upload is how many of a database's dump files reached one upload target.
type Upload struct {
	Target string
	Done   int
	Total  int
}

type dbStatus int

const (
	dbOK dbStatus = iota
	dbPartial
	dbFailed
)

func (r *DBResult) status() dbStatus {
	if r.DumpError != "" || (len(r.FailedTables) > 0 && r.TablesDumped == 0) {
		return dbFailed
	}
	reachedAny, complete := len(r.Uploads) == 0, true
	for _, u := range r.Uploads {
		if u.Done > 0 {
			reachedAny = true
		}
		if u.Done < u.Total {
			complete = false
		}
	}
	if !reachedAny {
		return dbFailed
	}
	if len(r.FailedTables) > 0 || !complete {
		return dbPartial
	}
	return dbOK
}

var run struct {
	mu      sync.Mutex
	start   time.Time
	dbs     []DBResult
	targets []string
}

// StartRun starts a run report: the results and the log of an earlier run are dropped.
func StartRun() {
	run.mu.Lock()
	run.start = time.Now()
	run.dbs = nil
	run.targets = nil
	run.mu.Unlock()
	RunLog.start()
}

// SetTargets names where the run uploads backups, for the report.
func SetTargets(targets []string) {
	run.mu.Lock()
	run.targets = slices.Clone(targets)
	run.mu.Unlock()
}

// RecordDB adds a database's result to the run report. A database that is backed up again
// on retry keeps its place, and the new result replaces the old one.
func RecordDB(r DBResult) {
	if len(r.Paths) > 0 {
		r.Files, r.Bytes = len(r.Paths), 0
		for _, p := range r.Paths {
			if info, err := os.Stat(p); err == nil {
				r.Bytes += info.Size()
			}
		}
		dirs := make([]string, len(r.Paths))
		for i, p := range r.Paths {
			dirs[i] = filepath.Dir(p)
		}
		r.dir = commonDir(dirs)
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	for i := range run.dbs {
		if run.dbs[i].Name == r.Name {
			r.attempts = run.dbs[i].attempts + 1
			run.dbs[i] = r
			return
		}
	}
	r.attempts = 1
	run.dbs = append(run.dbs, r)
}

// commonDir gives the deepest folder that is or holds each of dirs.
func commonDir(dirs []string) string {
	dir := ""
	for i, d := range dirs {
		d = filepath.Clean(d)
		if i == 0 {
			dir = d
			continue
		}
		for !within(d, dir) {
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return dir
}

func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// runReport is a finished run, as the report shows it.
type runReport struct {
	Host       string
	Start      time.Time
	End        time.Time
	DBs        []DBResult
	Targets    []string
	Log        []byte
	Errors     []string // the first errors, up to maxShownErrors
	ErrorCount int
}

func finishRun() *runReport {
	run.mu.Lock()
	r := &runReport{Start: run.start, End: time.Now(), DBs: slices.Clone(run.dbs), Targets: run.targets}
	run.mu.Unlock()
	r.Log, r.Errors, r.ErrorCount = RunLog.stop()
	r.Host = config.Parameters.Fqdn
	if r.Host == "" {
		r.Host, _ = os.Hostname()
	}
	return r
}

type runStatus int

const (
	runOK      runStatus = iota
	runWarning           // every database was backed up, but errors were logged
	runFailed
)

func (r *runReport) status() runStatus {
	if len(r.DBs) == 0 && r.ErrorCount > 0 {
		return runFailed
	}
	for i := range r.DBs {
		if r.DBs[i].status() != dbOK {
			return runFailed
		}
	}
	if r.ErrorCount > 0 {
		return runWarning
	}
	return runOK
}

// localDir gives the folder the run wrote its dump files to, or "" when every dump was
// streamed to S3.
func (r *runReport) localDir() string {
	var dirs []string
	for i := range r.DBs {
		if r.DBs[i].dir != "" {
			dirs = append(dirs, r.DBs[i].dir)
		}
	}
	return commonDir(dirs)
}

// SendRunReport ends the run report and emails it. It goes to the info recipients, and,
// when the run had errors, to the error recipients as well; with onlyOnError, a run
// without errors sends nothing.
func SendRunReport() {
	r := finishRun()
	if !emailStruct.Enabled || (len(r.DBs) == 0 && r.ErrorCount == 0) {
		return
	}
	recipients := reportRecipients(r.status() != runOK)
	if len(recipients) == 0 {
		return
	}
	m, err := newReportMessage(r, textFor(emailStruct.Language), logoDir())
	if err != nil {
		logger.Error("Couldn't build the backup report: " + err.Error())
		return
	}
	for _, c := range recipients {
		if err := sendMessage(c, m); err != nil {
			logger.Error("Couldn't send the backup report to " + c.To + " - Error: " + err.Error())
		}
	}
}

func reportRecipients(isError bool) []config.EmailConfig {
	if emailStruct.OnlyOnError && !isError {
		return nil
	}
	var configs []config.EmailConfig
	for _, c := range []config.EmailConfig{emailStruct.Info, emailStruct.Error} {
		if c.SmtpHost != "" && len(addresses(c.To)) > 0 && !slices.Contains(configs, c) {
			configs = append(configs, c)
		}
		if !isError {
			break
		}
	}
	return configs
}

func logoDir() string {
	if emailStruct.LogoDir != "" {
		return emailStruct.LogoDir
	}
	if runtime.GOOS == "windows" {
		return `C:\ProgramData\monodb-backup`
	}
	return "/usr/local/share/monodb-backup"
}

const (
	iconFile = "mono-icon.png"
	fullFile = "mono-full.png"
)

func newReportMessage(r *runReport, t *reportText, logos string) (*gomail.Message, error) {
	v := newReportView(r, t)
	m := gomail.NewMessage()
	for _, logo := range []struct {
		file string
		cid  *string
	}{{iconFile, &v.Icon}, {fullFile, &v.Full}} {
		path := filepath.Join(logos, logo.file)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			m.Embed(path)
			*logo.cid = logo.file
		}
	}
	var body bytes.Buffer
	if err := reportTemplate.Execute(&body, v); err != nil {
		return nil, err
	}
	m.SetHeader("Subject", v.Subject)
	m.SetBody("text/plain", v.plainText())
	m.AddAlternative("text/html", body.String())
	logData := r.Log
	m.Attach("monodb-backup-"+r.Start.Format("20060102-150405")+".log",
		gomail.SetHeader(map[string][]string{"Content-Type": {"text/plain; charset=utf-8"}}),
		gomail.SetCopyFunc(func(w io.Writer) error {
			_, err := w.Write(logData)
			return err
		}))
	return m, nil
}

//go:embed report.html
var reportHTML string

var reportTemplate = template.Must(template.New("report").Parse(reportHTML))

type palette struct{ FG, BG, BD string }

var (
	green = palette{FG: "#067647", BG: "#ecfdf3", BD: "#abefc6"}
	amber = palette{FG: "#b54708", BG: "#fffaeb", BD: "#fedf89"}
	red   = palette{FG: "#b42318", BG: "#fef3f2", BD: "#fecdca"}
)

type reportView struct {
	T           *reportText
	Lang        string
	Subject     string
	Status      palette
	Headline    string
	DateLine    string
	Tiles       []tileView
	Disk        *diskView
	Details     []detailView
	DBs         []dbView
	Errors      []string
	ErrorsTitle string
	ErrorsNote  string
	Footer      string
	Icon, Full  string // content ids of the logos, "" when a logo is missing
}

type tileView struct{ Label, Value, Color string }

type detailView struct {
	Label  string
	Values []string
	Mono   bool
}

type dbView struct {
	Name, Label, Size, Files string
	Status                   palette
	Notes                    []string
	NoteColor                string
}

type diskView struct {
	Label, Summary, PctText string
	Pct, Rest               int
	Bar, Text               string
}

func newReportView(r *runReport, t *reportText) *reportView {
	v := &reportView{T: t, Lang: t.lang}
	var statusWord string
	switch r.status() {
	case runOK:
		v.Status, v.Headline, statusWord = green, t.HeadOK, t.StatusOK
	case runWarning:
		v.Status, v.Headline, statusWord = amber, t.HeadWarn, t.StatusWarn
	default:
		v.Status, v.Headline, statusWord = red, t.HeadFail, t.StatusFail
	}
	v.Subject = fmt.Sprintf(t.Subject, statusWord, r.Host, t.dateOf(r.Start))
	v.DateLine = r.Host + " · " + t.dateOf(r.Start) + " " + t.weekday(r.Start)

	var total int64
	files := 0
	for i := range r.DBs {
		db := &r.DBs[i]
		total += db.Bytes
		files += db.Files
		v.DBs = append(v.DBs, newDBView(db, t))
	}
	errColor := green.FG
	if r.ErrorCount > 0 {
		errColor = red.FG
	}
	v.Tiles = []tileView{
		{t.Duration, t.duration(r.End.Sub(r.Start)), "#111827"},
		{t.TotalSize, t.size(total), "#111827"},
		{t.Files, t.count(files), "#111827"},
		{t.Errors, t.count(r.ErrorCount), errColor},
	}

	local := r.localDir()
	share := ""
	if local != "" {
		share = shareLocation(existingDir(local))
		v.Disk = newDiskView(local, share != "", t)
	}
	v.Details = append(v.Details, detailView{Label: t.Engine, Values: []string{engineName()}})
	if local != "" && !config.Parameters.RemoveLocal {
		shown := local
		if share != "" {
			shown = share
		}
		v.Details = append(v.Details, detailView{Label: t.Location, Values: []string{shown}, Mono: true})
	}
	if len(r.Targets) > 0 {
		v.Details = append(v.Details, detailView{Label: t.Targets, Values: r.Targets, Mono: true})
	}
	encryption := t.EncNone
	if config.Parameters.ArchivePass != "" {
		encryption = "7z, AES-256"
	}
	v.Details = append(v.Details,
		detailView{Label: t.Start, Values: []string{t.dateTimeOf(r.Start)}},
		detailView{Label: t.End, Values: []string{t.dateTimeOf(r.End)}},
		detailView{Label: t.Encryption, Values: []string{encryption}},
	)

	v.Errors = r.Errors
	v.ErrorsTitle = fmt.Sprintf(t.ErrorsTitle, r.ErrorCount)
	if r.ErrorCount > len(r.Errors) {
		v.ErrorsNote = fmt.Sprintf(t.ErrorsFirst, len(r.Errors))
	}
	v.Footer = fmt.Sprintf(t.Footer, r.Start.Format("MST"))
	return v
}

func newDBView(db *DBResult, t *reportText) dbView {
	d := dbView{Name: db.Name, Size: t.size(db.Bytes), Files: t.count(db.Files)}
	switch db.status() {
	case dbOK:
		d.Status, d.Label, d.NoteColor = green, t.DBOK, "#6b7280"
	case dbPartial:
		d.Status, d.Label, d.NoteColor = amber, t.DBPartial, amber.FG
	default:
		d.Status, d.Label, d.NoteColor = red, t.DBFailed, red.FG
	}
	if db.DumpError != "" {
		d.Size, d.Files = "-", "-"
		d.Notes = append(d.Notes, shorten(oneLine(db.DumpError), 300))
	}
	if n := len(db.FailedTables); n > 0 {
		names := db.FailedTables
		if n > 10 {
			names = append(slices.Clone(names[:10]), "…")
		}
		d.Notes = append(d.Notes, fmt.Sprintf(t.TablesFail, n, strings.Join(names, ", ")))
	}
	for _, u := range db.Uploads {
		switch {
		case u.Done == 0:
			d.Notes = append(d.Notes, fmt.Sprintf(t.UploadFail, u.Target))
		case u.Done < u.Total:
			d.Notes = append(d.Notes, fmt.Sprintf(t.UploadPart, u.Target, u.Done, u.Total))
		}
	}
	if db.attempts > 1 {
		d.Notes = append(d.Notes, t.Retried)
	}
	return d
}

func newDiskView(dir string, isShare bool, t *reportText) *diskView {
	size, used, avail, err := diskUsage(existingDir(dir))
	if err != nil || used+avail == 0 {
		return nil
	}
	// Like df: the share of the space users can have that is used, rounded up.
	pct := int((used*100 + used + avail - 1) / (used + avail))
	pct = min(pct, 100)
	d := &diskView{
		Label:   t.DiskUsage,
		Summary: fmt.Sprintf(t.DiskSummary, t.size(int64(used)), t.size(int64(size)), t.size(int64(avail))),
		PctText: fmt.Sprintf(t.DiskPercent, pct),
		Pct:     pct,
		Rest:    100 - pct,
		Bar:     "#12b76a",
		Text:    green.FG,
	}
	if isShare {
		d.Label = t.ShareUsage
	}
	switch {
	case pct >= 90:
		d.Bar, d.Text = "#d92d20", red.FG
	case pct >= 80:
		d.Bar, d.Text = "#f79009", amber.FG
	}
	return d
}

// existingDir gives dir, or its nearest parent that exists: with removeLocal the run's
// folder is gone by the time the report is made.
func existingDir(dir string) string {
	for {
		if _, err := os.Stat(dir); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return dir
		}
		dir = parent
	}
}

// plainText is the report for mail clients that don't show HTML.
func (v *reportView) plainText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n%s\n\n", v.Headline, v.DateLine)
	for _, tile := range v.Tiles {
		fmt.Fprintf(&b, "%s: %s\n", tile.Label, tile.Value)
	}
	if v.Disk != nil {
		fmt.Fprintf(&b, "%s: %s (%s)\n", v.Disk.Label, v.Disk.Summary, v.Disk.PctText)
	}
	fmt.Fprintf(&b, "\n%s\n", v.T.Details)
	for _, d := range v.Details {
		fmt.Fprintf(&b, "- %s: %s\n", d.Label, strings.Join(d.Values, ", "))
	}
	if len(v.DBs) > 0 {
		fmt.Fprintf(&b, "\n%s\n", v.T.Databases)
		for _, db := range v.DBs {
			if db.Size == "-" {
				fmt.Fprintf(&b, "- %s: %s\n", db.Name, db.Label)
			} else {
				fmt.Fprintf(&b, "- %s: %s, %s\n", db.Name, db.Label, db.Size)
			}
			for _, note := range db.Notes {
				fmt.Fprintf(&b, "    %s\n", note)
			}
		}
	}
	if len(v.Errors) > 0 {
		fmt.Fprintf(&b, "\n%s\n", v.ErrorsTitle)
		for _, e := range v.Errors {
			fmt.Fprintf(&b, "%s\n", e)
		}
		if v.ErrorsNote != "" {
			fmt.Fprintf(&b, "%s\n", v.ErrorsNote)
		}
	}
	fmt.Fprintf(&b, "\n%s\n%s\n", v.Footer, v.T.FooterLog)
	return b.String()
}
