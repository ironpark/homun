package ui

import (
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
)

func splitLocation(loc string) (string, int) {
	i := strings.LastIndexByte(loc, ':')
	if i < 0 {
		return "", 0
	}
	file := loc[:i]
	n, err := strconv.Atoi(loc[i+1:])
	if err != nil || n < 1 || !strings.HasSuffix(file, ".go") || !fs.ValidPath(file) || strings.ContainsAny(file, "\\:") {
		return "", 0
	}
	return file, n
}

// LoadSources snapshots only referenced files, before mounting any widgets.
// sched retains just the parent directory and filename. Reject ambiguous
// suffixes, and never let a trace select files outside the opted-in root.
func (d *Document) LoadSources(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	d.sourceRoot = dir
	wanted := map[string]string{}
	add := func(loc string) {
		if f, _ := splitLocation(loc); f != "" {
			wanted[f] = ""
		}
	}
	if d.Sched != nil {
		for _, e := range d.Sched.Events {
			add(e.Location)
		}
	}
	if d.DST != nil {
		for _, e := range d.DST.Events {
			add(e.Location)
		}
	}
	if d.Linearize != nil {
		for _, e := range d.Linearize.Operations {
			add(e.Location)
		}
	}
	for _, disk := range d.Disks {
		for _, e := range disk.Events {
			add(e.Location)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	base := filepath.Base(abs)
	err = fs.WalkDir(root.FS(), ".", func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			if e.Name() == ".git" || e.Name() == "vendor" {
				return fs.SkipDir
			}
			return nil
		}
		if !e.Type().IsRegular() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		for suffix := base + "/" + path; ; {
			if prev, ok := wanted[suffix]; ok {
				if prev == "" {
					wanted[suffix] = path
				} else {
					wanted[suffix] = "-"
				}
			}
			_, rest, ok := strings.Cut(suffix, "/")
			if !ok {
				break
			}
			suffix = rest
		}
		return nil
	})
	if err != nil {
		return err
	}
	d.sources = map[string][]string{}
	remaining := int64(16 << 20)
	for _, key := range slices.Sorted(maps.Keys(wanted)) {
		path := wanted[key]
		if remaining == 0 {
			break
		}
		if path == "" || path == "-" {
			continue
		}
		f, err := root.Open(filepath.FromSlash(path))
		if err != nil {
			continue
		}
		limit := min(remaining, 2<<20)
		stat, err := f.Stat()
		if err != nil || !stat.Mode().IsRegular() || stat.Size() > limit {
			f.Close()
			continue
		}
		data, err := io.ReadAll(io.LimitReader(f, limit+1))
		f.Close()
		if err != nil || int64(len(data)) > limit {
			continue
		}
		remaining -= int64(len(data))
		d.sources[key] = strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	}
	return nil
}

type snippet struct{ location, example string }

func (m *model) goPanel(src ggui.Source[snippet]) ggui.Widget {
	return ggui.View(src, func(s snippet) ggui.Widget {
		file, n := splitLocation(s.location)
		lines := m.doc.sources[file]
		if n > 0 && n <= len(lines) {
			start, end := max(1, n-2), min(len(lines), n+2)
			return m.codePanel(listing{title: s.location, lang: "go", code: strings.Join(lines[start-1:end], "\n"), first: start, active: n})
		}
		var example ggui.Widget
		if s.example != "" {
			title := m.tr("Go example")
			if m.doc.demo && s.location != "" {
				title += " · " + s.location
			}
			example = m.codePanel(listing{title: title, lang: "go", code: s.example})
		}
		if s.location == "" || m.doc.demo {
			return example
		}
		msg := m.tr("Go source unavailable · ") + s.location
		if m.doc.sources == nil {
			msg = s.location + m.tr(" · Open with -source-root to see source.")
		}
		if example == nil {
			return ui.Caption(msg)
		}
		return widget.Column(ui.Caption(msg), example).Stretch().Gap(6)
	})
}

func networkExample(e TraceEvent) string {
	switch e.Kind {
	case "SEND", "DROP_CUT", "DROP_CRASH", "DROP_FULL":
		return fmt.Sprintf("net.Send(%q, %q, payload)", e.From, e.To)
	case "DELIVER":
		return fmt.Sprintf("env, ok := net.Deliver(%d)", e.ID)
	case "DUP":
		return fmt.Sprintf("dup, ok := net.Duplicate(%d)", e.DupOf)
	case "DROP":
		return fmt.Sprintf("net.Drop(%d)", e.ID)
	case "CUT":
		return fmt.Sprintf("net.Cut(%q, %q)", e.From, e.To)
	case "HEAL":
		return fmt.Sprintf("net.Heal(%q, %q)", e.From, e.To)
	case "CRASH":
		return fmt.Sprintf("net.Crash(%q)", e.From)
	case "RESTART":
		return fmt.Sprintf("net.Restart(%q)", e.From)
	case "ADVANCE":
		return fmt.Sprintf("dt, err := time.ParseDuration(%q)\nif err == nil { net.Advance(dt) }", e.Detail)
	case "DELAY":
		return fmt.Sprintf("net.SetDelay(%q, %q, delay)", e.From, e.To)
	}
	return "events := net.Trace()"
}

func diskExample(e DiskEvent) string {
	switch e.Kind {
	case "CREATE":
		return fmt.Sprintf("f, err := disk.Create(%q)", e.Path)
	case "WRITE":
		return fmt.Sprintf("// Open file: %q\nn, err := f.WriteAt(data, off)", e.Path)
	case "SYNC":
		return fmt.Sprintf("// Open file: %q\nerr := f.Sync()", e.Path)
	case "DIRSYNC":
		return fmt.Sprintf("err := disk.SyncDir(%q)", e.Path)
	case "SYNCALL":
		return "err := disk.SyncAll()"
	case "POWERLOSS":
		return "report := disk.PowerLoss(plan)"
	case "REBOOT":
		return "disk.Reboot()"
	case "READ":
		return fmt.Sprintf("data, err := disk.ReadFile(%q)", e.Path)
	case "REMOVE":
		return fmt.Sprintf("err := disk.Remove(%q)", e.Path)
	case "MKDIR":
		return fmt.Sprintf("err := disk.Mkdir(%q, 0755)", e.Path)
	}
	return "events, omitted := disk.Trace()"
}

func transferExample(loc string) string {
	_, line := splitLocation(loc)
	switch line {
	case 18:
		return "var a, b sched.Mutex\nvar wg sched.WaitGroup"
	case 20:
		return "wg.Go(func() { transfer(&a, &b) })"
	case 24:
		return "wg.Go(func() { transfer(&b, &a) })"
	case 28:
		return "wg.Wait()"
	case 35, 37, 41:
		return "a.Lock()\ndefer a.Unlock()\nb.Lock()\ndefer b.Unlock()"
	case 47, 49, 53:
		return "b.Lock()\ndefer b.Unlock()\na.Lock()\ndefer a.Unlock()"
	}
	return ""
}
