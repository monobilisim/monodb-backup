package backup

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Recovery from the dumps that backupAsTables makes. Each table was dumped at a moment of its
// own, so they are loaded in stages: the binary logs are replayed for the tables loaded so far
// up to the moment of the next ones, which then join in.
//
// Foreign keys limit the order. What ON DELETE CASCADE and the like do to a table is not in the
// binary log, it happens again when the change to the parent table is replayed. So the parent
// has to be there by then, unless it saw no such change. dumpOrder makes the dumps fit.

// point is a position in r.logs.
type point struct {
	log int
	pos int64
}

func comparePoints(a, b point) int {
	return cmp.Or(cmp.Compare(a.log, b.log), cmp.Compare(a.pos, b.pos))
}

// tableDump is the dump of one table or view.
type tableDump struct {
	table string
	file  archivedFile
	at    point
	view  bool
	keys  []parentKey
}

// parentKey is a foreign key through which a change to the parent changes the table.
type parentKey struct {
	parent  string
	cascade bool // ON DELETE CASCADE
}

var tableDumpName = regexp.MustCompile(`^(.+)-` + dumpStampPattern + `$`)

// tableDumps lists the dumps of single tables of db that were complete before the given time,
// the newest first.
func tableDumps(files []archivedFile, db string, before time.Time) map[string][]archivedFile {
	found := map[string][]archivedFile{}
	for _, f := range files {
		parts := strings.Split(f.key, "/")
		if len(parts) < 2 || parts[0] == "Binlog" || parts[len(parts)-2] != db || !f.modified.Before(before) {
			continue
		}
		name, ok := strings.CutPrefix(parts[len(parts)-1], db+"_")
		if m := tableDumpName.FindStringSubmatch(name); ok && m != nil {
			found[m[1]] = append(found[m[1]], f)
		}
	}
	for _, list := range found {
		slices.SortStableFunc(list, func(a, b archivedFile) int { return b.modified.Compare(a.modified) })
	}
	return found
}

func newestTableDump(dumps map[string][]archivedFile) time.Time {
	var newest time.Time
	for _, list := range dumps {
		if list[0].modified.After(newest) {
			newest = list[0].modified
		}
	}
	return newest
}

// skippedByRun tells whether a whole backup run went by without a dump of the table.
func skippedByRun(dumps map[string][]archivedFile, table string) bool {
	for _, list := range dumps {
		if len(list) > 1 && list[1].modified.After(dumps[table][0].modified) {
			return true
		}
	}
	return false
}

// --- the top of a dump ---

var (
	errEnough  = errors.New("read enough")
	actingKey  = regexp.MustCompile("(?m)^\\s*CONSTRAINT `(?:[^`]|``)+` FOREIGN KEY .* REFERENCES `((?:[^`]|``)+)` \\([^)]*\\)(.*)$")
	viewHeader = regexp.MustCompile(`(?m)^-- Temporary (?:table|view) structure for view `)
)

// dumpHead reads a dump of one table up to where its rows start.
type dumpHead struct {
	text []byte
	view bool
	done bool
}

func (h *dumpHead) Write(b []byte) (int, error) {
	h.text = append(h.text, b...)
	h.view = viewHeader.Match(h.text)
	h.done = h.view || bytes.Contains(h.text, []byte("\n"+dataOf))
	if h.done || len(h.text) > 4<<20 {
		return 0, errEnough
	}
	return len(b), nil
}

func (h *dumpHead) parentKeys() []parentKey {
	var keys []parentKey
	for _, m := range actingKey.FindAllSubmatch(h.text, -1) {
		if rules := string(m[2]); strings.Contains(rules, " CASCADE") || strings.Contains(rules, " SET NULL") {
			keys = append(keys, parentKey{strings.ReplaceAll(string(m[1]), "``", "`"), strings.Contains(rules, "ON DELETE CASCADE")})
		}
	}
	return keys
}

func (r *recovery) readTableDump(table string, file archivedFile, stop stopPoint) (tableDump, error) {
	d := tableDump{table: table, file: file}
	var head dumpHead
	if err := r.unpack(file.key, &head); !head.done {
		if err == nil || cutOff(err) {
			return d, incompleteDump{file.key}
		}
		return d, fmt.Errorf("%s: %w", file.key, err)
	}
	m := dumpPosition.FindSubmatch(head.text)
	if m == nil {
		return d, fmt.Errorf("%s: %w", file.key, errNoPosition)
	}
	first, _, err := logRange(r.logs, string(m[1]), file.modified, stop)
	if err != nil {
		return d, fmt.Errorf("%s: %w", file.key, err)
	}
	pos, err := strconv.ParseInt(string(m[2]), 10, 64)
	d.at, d.view, d.keys = point{first, pos}, head.view, head.parentKeys()
	return d, err
}

// --- what happened between the dumps ---

// segment is what the binary logs say about the time between two points.
type segment struct {
	changed    map[string]bool // tables with changed rows
	removed    map[string]bool // those with deleted or updated ones, on which foreign keys act
	statements map[string]bool // DDL
}

// mentions tells whether a statement names a table. A long one was cut off, and could name any.
func mentions(statement, table string) bool {
	if len(statement) >= statementLimit || databaseDDL.MatchString(statement) {
		return true
	}
	word := func(c byte) bool {
		return c == '_' || c == '$' || c >= 0x80 || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	for i := 0; ; {
		n := strings.Index(statement[i:], table)
		if n < 0 {
			return false
		}
		start, end := i+n, i+n+len(table)
		if (start == 0 || !word(statement[start-1])) && (end == len(statement) || !word(statement[end])) {
			return true
		}
		i = start + 1
	}
}

var databaseDDL = regexp.MustCompile(`(?i)^(CREATE|DROP|ALTER)\s+(OR\s+REPLACE\s+)?(DATABASE|SCHEMA)\b`)

func (s segment) defines(table string) bool {
	for statement := range s.statements {
		if mentions(statement, table) {
			return true
		}
	}
	return false
}

// segments reads the binary logs from the first to the last of the points, which are sorted.
func (r *recovery) segments(points []point) ([]segment, error) {
	segs := make([]segment, len(points)-1)
	for i := range segs {
		segs[i] = segment{map[string]bool{}, map[string]bool{}, map[string]bool{}}
	}
	if len(segs) == 0 {
		return nil, nil
	}
	last := points[len(points)-1]
	for i := points[0].log; i <= last.log; i++ {
		path, err := r.fetchLog(r.logs[i])
		if err != nil {
			return nil, err
		}
		err = r.scanLog(path, func(t transaction) bool {
			at := point{i, t.start}
			if comparePoints(at, last) >= 0 {
				return false
			}
			k, exact := slices.BinarySearchFunc(points, at, comparePoints)
			if !exact {
				k--
			}
			if k < 0 {
				return true
			}
			for name, c := range t.changes {
				if table, ok := strings.CutPrefix(name, r.opts.DB+"."); ok {
					segs[k].changed[table] = true
					if c.deletes+c.updates > 0 {
						segs[k].removed[table] = true
					}
				}
			}
			if t.ddl && (t.db == r.opts.DB || strings.Contains(t.statement, r.opts.DB) || len(t.statement) >= statementLimit) {
				segs[k].statements[t.statement] = true
			}
			return true
		})
		if err != nil {
			return nil, err
		}
		if i < last.log {
			_ = os.Remove(path)
		}
	}
	return segs, nil
}

// --- the plan ---

// tablePlan says which dumps to load, and at which of the points.
type tablePlan struct {
	points []point
	segs   []segment
	dumps  map[string]tableDump
	stage  map[string]int // index in points
	// tables without a dump, which have to be created by the binary logs
	created []string
	// tables of which only an old dump is left, since they were dropped
	dropped []string
}

// ancestors lists the tables whose changes can change table through foreign keys.
func (p *tablePlan) ancestors(table string) []string {
	list := []string{table}
	for i := 0; i < len(list); i++ {
		for _, key := range p.dumps[list[i]].keys {
			if !slices.Contains(list, key.parent) {
				list = append(list, key.parent)
			}
		}
	}
	return list[1:]
}

// acts tells whether foreign keys to table could have done something in a segment.
func (p *tablePlan) acts(table string, seg int) bool {
	for _, name := range append(p.ancestors(table), table) {
		if p.segs[seg].removed[name] || p.segs[seg].defines(name) {
			return true
		}
	}
	return false
}

// changes tells whether the table is different at the end of a segment.
func (p *tablePlan) changes(table string, seg int) bool {
	if p.segs[seg].changed[table] || p.segs[seg].defines(table) {
		return true
	}
	return slices.ContainsFunc(p.ancestors(table), func(name string) bool { return p.acts(name, seg) })
}

// tooNew returns a table whose dump is newer than that of one its foreign keys act on, with a
// change in between that the other one would miss.
func (p *tablePlan) tooNew() (parent, child string) {
	for _, child := range sortedKeys(p.dumps) {
		from := p.index(child)
		for _, key := range p.dumps[child].keys {
			if _, ok := p.dumps[key.parent]; !ok || key.parent == child {
				continue
			}
			for seg := from; seg < p.index(key.parent); seg++ {
				if p.acts(key.parent, seg) {
					return key.parent, child
				}
			}
		}
	}
	return "", ""
}

func (p *tablePlan) index(table string) int {
	i, _ := slices.BinarySearchFunc(p.points, p.dumps[table].at, comparePoints)
	return i
}

// setStages picks as few points as possible to load the tables at. A dump is good for any
// point that no change to its table lies in between. Views come last, since they need their tables.
func (p *tablePlan) setStages() {
	type span struct {
		table    string
		from, to int
	}
	var tables, views []span
	for _, name := range sortedKeys(p.dumps) {
		s := span{name, p.index(name), p.index(name)}
		for s.from > 0 && !p.changes(name, s.from-1) {
			s.from--
		}
		for s.to < len(p.segs) && !p.changes(name, s.to) {
			s.to++
		}
		if p.dumps[name].view {
			views = append(views, s)
		} else {
			tables = append(tables, s)
		}
	}
	slices.SortStableFunc(tables, func(a, b span) int { return cmp.Compare(a.to, b.to) })
	p.stage = map[string]int{}
	current := -1
	for _, s := range tables {
		if current < s.from {
			current = s.to
		}
		p.stage[s.table] = current
	}
	current = max(current, 0)
	for _, s := range views {
		current = max(current, s.from)
	}
	for _, s := range views {
		p.stage[s.table] = current
		if s.to < current {
			logger.Warn("The view " + s.table + " was changed during the backup; it is recovered as it was before that")
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	var names []string
	for name := range m {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// planTables chooses the dumps to load. affected and load are as in rebuild.
func (r *recovery) planTables(files map[string][]archivedFile, stop stopPoint, affected, load []string, cascade bool) (*tablePlan, error) {
	whole := load == nil
	older := map[string]int{} // how many dumps to go back
	heads := map[string]tableDump{}
	head := func(table string) (tableDump, error) {
		for {
			if older[table] >= len(files[table]) {
				return tableDump{}, fmt.Errorf("no dump of %s that goes with the others", table)
			}
			file := files[table][older[table]]
			d, ok := heads[file.key]
			if !ok {
				var err error
				if d, err = r.readTableDump(table, file, stop); err != nil {
					return d, err
				}
				heads[file.key] = d
			}
			if stop.pos == 0 || comparePoints(d.at, point{stop.log, stop.pos}) <= 0 {
				return d, nil
			}
			older[table]++
		}
	}
	// To see its foreign keys, an encrypted dump on S3 has to be downloaded to its end.
	readAll := cascade && !whole && !(usesS3() && strings.HasSuffix(files[sortedKeys(files)[0]][0].key, ".7z"))
	if cascade && !whole && !readAll {
		logger.Warn("Foreign keys that were dropped since the backup are not followed: finding them needs a download of every dump")
	}

	for {
		plan := &tablePlan{dumps: map[string]tableDump{}}
		if whole {
			for _, name := range sortedKeys(files) {
				if skippedByRun(files, name) && !onLive(r.opts.DB, name) {
					logger.Warn(name + " is not on the live server, and the last backup before the point to recover has no dump of it; it is left out")
					plan.dropped = append(plan.dropped, name)
					continue
				}
				d, err := head(name)
				if err != nil {
					return nil, err
				}
				plan.dumps[name] = d
			}
		} else {
			var children []tableDump
			if readAll {
				for _, name := range sortedKeys(files) {
					d, err := head(name)
					if errors.As(err, new(incompleteDump)) {
						return nil, err
					}
					if err != nil { // not one that is needed, or it fails below
						logger.Info("Foreign keys not checked: " + err.Error())
						continue
					}
					children = append(children, d)
				}
			}
			down := slices.Clone(affected)
			for i := 0; i < len(down); i++ {
				for _, d := range children {
					if slices.Contains(d.keys, parentKey{down[i], true}) && !slices.Contains(down, d.table) {
						down = append(down, d.table)
					}
				}
			}
			names := slices.Clone(down)
			for _, name := range load {
				if !slices.Contains(names, name) {
					names = append(names, name)
				}
			}
			for i := 0; i < len(names); i++ {
				if len(files[names[i]]) == 0 {
					plan.created = append(plan.created, names[i])
					continue
				}
				d, err := head(names[i])
				if err != nil {
					return nil, err
				}
				if d.view {
					return nil, errors.New(d.table + " is a view; recover the whole database, or the tables it reads")
				}
				plan.dumps[d.table] = d
				for _, key := range d.keys {
					if !slices.Contains(names, key.parent) {
						names = append(names, key.parent)
					}
				}
			}
		}
		if len(plan.dumps) == 0 {
			return nil, errors.New("no dump of " + strings.Join(plan.created, ", "))
		}
		for _, d := range plan.dumps {
			plan.points = append(plan.points, d.at)
		}
		slices.SortFunc(plan.points, comparePoints)
		plan.points = slices.Compact(plan.points)
		var err error
		if plan.segs, err = r.segments(plan.points); err != nil {
			return nil, err
		}
		parent, child := plan.tooNew()
		if parent == "" {
			plan.setStages()
			return plan, nil
		}
		if older[parent]++; older[parent] >= len(files[parent]) {
			return nil, fmt.Errorf("no dump of %s from before the one of %s: rows that its foreign key changed in between are not in the binary logs", parent, child)
		}
		logger.Info("Using an older dump of " + parent + ", since the foreign key of " + child + " acted on it between their dumps")
	}
}

func onLive(db, table string) bool {
	live, err := openLive()
	if err != nil {
		return true
	}
	defer func() { _ = live.Close() }()
	var n int
	err = live.QueryRow("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", db, table).Scan(&n)
	return err != nil || n > 0
}

// --- carrying it out ---

// rebuildFromTables is rebuild for dumps of single tables.
func (r *recovery) rebuildFromTables(plan *tablePlan, stop stopPoint, whole bool) ([]string, error) {
	loaded := slices.Clone(plan.created)
	pending := sortedKeys(plan.dumps)
	filter := func() logFilter {
		if whole {
			return logFilter{except: append(slices.Clone(pending), plan.dropped...)}
		}
		return logFilter{only: loaded}
	}
	var keys []foreignKey
	at := 0 // where the loaded tables are
	replay := func(run func(logFilter) error) error {
		inside := loaded
		if whole {
			var err error
			if inside, err = r.strings("SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE'", r.opts.DB); err != nil {
				return err
			}
		}
		if err := r.restoreKeys(keys); err != nil {
			return err
		}
		var err error
		if keys, err = r.dropOuterKeys(inside); err != nil {
			return err
		}
		if err := run(filter()); err != nil {
			if len(plan.created) > 0 {
				return fmt.Errorf("%w; there is no dump of %s from before that", err, strings.Join(plan.created, ", "))
			}
			return err
		}
		return nil
	}
	changed := func(to int) bool {
		for seg := at; seg < to; seg++ {
			if whole && len(plan.segs[seg].changed)+len(plan.segs[seg].statements) > 0 ||
				slices.ContainsFunc(loaded, func(name string) bool { return plan.changes(name, seg) }) {
				return true
			}
		}
		return false
	}
	for stage := range plan.points {
		var tables, views []string
		for _, name := range pending {
			if plan.stage[name] != stage {
				continue
			}
			if plan.dumps[name].view {
				views = append(views, name)
			} else {
				tables = append(tables, name)
			}
		}
		if len(tables)+len(views) == 0 {
			continue
		}
		if changed(stage) {
			from, to := plan.points[at], plan.points[stage]
			logger.Info(fmt.Sprintf("Bringing the loaded tables to %s position %d, where the next ones were dumped", r.logs[to.log].name, to.pos))
			if err := replay(func(f logFilter) error { return r.replay(f, from.log, to.log, from.pos, to.pos) }); err != nil {
				return nil, err
			}
		}
		at = stage
		for _, name := range tables {
			logger.Info("Loading " + plan.dumps[name].file.key)
			if _, err := r.loadDump(plan.dumps[name].file, nil); err != nil {
				return nil, fmt.Errorf("%s: %w", plan.dumps[name].file.key, err)
			}
		}
		if err := r.loadViews(plan, views); err != nil {
			return nil, err
		}
		loaded = append(append(loaded, tables...), views...)
		pending = slices.DeleteFunc(pending, func(name string) bool { return plan.stage[name] == stage })
	}

	from, last := plan.points[at], stop.log
	if stop.pos == 0 {
		for i, log := range r.logs {
			if !log.created.After(stop.until) {
				last = i
			}
		}
		var err error
		if stop.pos, err = r.positionAt(r.logs[last], stop.until); err != nil {
			return nil, err
		}
	}
	logger.Info(fmt.Sprintf("Replaying %d binary log(s) from %s position %d", last-from.log+1, r.logs[from.log].name, from.pos))
	if stop.pos == 0 || comparePoints(from, point{last, stop.pos}) < 0 {
		if err := replay(func(f logFilter) error { return r.replay(f, from.log, last, from.pos, stop.pos) }); err != nil {
			return nil, err
		}
	}
	if err := r.restoreKeys(keys); err != nil {
		return nil, err
	}
	if whole {
		return nil, nil
	}
	for _, name := range plan.created {
		n, err := r.strings("SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", r.opts.DB, name)
		if err != nil {
			return nil, err
		}
		if len(n) > 0 {
			continue
		}
		later, err := r.createdAfter(name, point{last, stop.pos})
		if err != nil {
			return nil, err
		}
		if !later {
			return nil, errors.New("there is no dump of " + name + ", and the binary logs since the other dumps don't create it; its backup may have failed")
		}
	}
	return loaded, nil
}

// loadViews loads views, which can need each other.
func (r *recovery) loadViews(plan *tablePlan, views []string) error {
	for len(views) > 0 {
		var failed []string
		var reason error
		for _, name := range views {
			if _, err := r.loadDump(plan.dumps[name].file, nil); err != nil {
				if r.ctx.Err() != nil {
					return err
				}
				failed, reason = append(failed, name), err
			}
		}
		if len(failed) == len(views) {
			logger.Warn("These views are left out: " + strings.Join(failed, ", ") + ": " + reason.Error())
			for _, name := range failed {
				if err := r.exec("DROP VIEW IF EXISTS " + quote(r.opts.DB) + "." + quote(name)); err != nil {
					logger.Warn(err.Error())
				}
			}
			plan.dropped = append(plan.dropped, failed...)
			return nil
		}
		views = failed
	}
	return nil
}

var createsTable = regexp.MustCompile(`(?is)^(CREATE\s.*TABLE|RENAME\s+TABLE|ALTER\s+TABLE.*\sRENAME\s)`)

// createdAfter tells whether a table was created after a point.
func (r *recovery) createdAfter(table string, from point) (bool, error) {
	found := false
	for i := from.log; i < len(r.logs) && !found; i++ {
		path, err := r.fetchLog(r.logs[i])
		if err != nil {
			return false, err
		}
		err = r.scanLog(path, func(t transaction) bool {
			found = t.ddl && comparePoints(point{i, t.start}, from) >= 0 && createsTable.MatchString(t.statement) && mentions(t.statement, table)
			return !found
		})
		if err != nil {
			return false, err
		}
		if i > from.log {
			_ = os.Remove(path)
		}
	}
	return found, nil
}

// --- the backup side ---

// dumpOrder puts tables before those that their foreign keys act on, and views last, so that
// a single backup run is enough to recover from. The list is left as it is when that fails.
func dumpOrder(db string, tables []string) []string {
	live, err := openLive()
	if err != nil {
		logger.Warn("Tables are dumped in alphabetical order: " + err.Error())
		return tables
	}
	defer func() { _ = live.Close() }()
	list := func(query string, args ...any) []string {
		rows, queryErr := live.Query(query, args...)
		if queryErr != nil {
			err = queryErr
			return nil
		}
		defer func() { _ = rows.Close() }()
		var found []string
		for rows.Next() {
			var s string
			if scanErr := rows.Scan(&s); scanErr != nil {
				err = scanErr
				return nil
			}
			found = append(found, s)
		}
		err = cmp.Or(err, rows.Err())
		return found
	}
	refs := list("SELECT DISTINCT CONCAT(TABLE_NAME, '/', REFERENCED_TABLE_NAME) FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = ? AND UNIQUE_CONSTRAINT_SCHEMA = ? AND "+actingRules, db, db)
	views := list("SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'VIEW'", db)
	if err != nil {
		logger.Warn("Tables are dumped in alphabetical order: " + err.Error())
		return tables
	}
	ordered := parentsFirst(tables, refs)
	slices.SortStableFunc(ordered, func(a, b string) int {
		rank := func(name string) int {
			if slices.Contains(views, name) {
				return 1
			}
			return 0
		}
		return rank(a) - rank(b)
	})
	return ordered
}
