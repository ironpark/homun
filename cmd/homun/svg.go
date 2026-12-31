package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	homunui "github.com/ironpark/homun/cmd/homun/internal/ui"
)

func runSVG(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("homun svg", flag.ContinueOnError)
	fs.SetOutput(stderr)
	outPath := fs.String("o", "", "output SVG file path (default or \"-\" writes to stdout)")
	theme := fs.String("theme", string(homunui.SVGThemeAuto), "color theme: auto, dark, or light")
	section := fs.String("section", string(homunui.SVGSectionAll), "trace section to render: all, dst, linearize, disk, or sched")
	width := fs.Int("width", 1120, "SVG canvas width in pixels (640..2400)")
	maxEvents := fs.Int("max-events", 60, "maximum retained events per timeline section (10..500)")
	title := fs.String("title", "", "optional diagram title override")
	demo := fs.Bool("demo", false, "render built-in demo traces (DST, linearizability, concurrency, disk)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("homun svg: expected at most 1 trace JSON file, got %d (%s)", fs.NArg(), strings.Join(fs.Args(), " "))
	}
	if *demo && fs.NArg() > 0 {
		return fmt.Errorf("homun svg: -demo cannot be combined with trace file %q", fs.Arg(0))
	}
	if !*demo && fs.NArg() == 0 {
		return fmt.Errorf("homun svg: missing trace JSON file (pass a HOMUN_TRACE_JSON file or -demo)")
	}

	var doc *homunui.Document
	if *demo {
		doc = homunui.DemoDocument()
	} else {
		var err error
		doc, err = homunui.LoadFile(fs.Arg(0))
		if err != nil {
			return fmt.Errorf("homun svg: %w", err)
		}
	}

	opts := homunui.SVGOptions{
		Theme:     homunui.SVGTheme(*theme),
		Section:   homunui.SVGSection(*section),
		Width:     *width,
		MaxEvents: *maxEvents,
		Title:     *title,
	}

	if *outPath == "" || *outPath == "-" {
		svg, err := homunui.RenderSVG(doc, opts)
		if err != nil {
			return err
		}
		_, err = io.WriteString(stdout, svg)
		return err
	}

	if err := homunui.WriteSVG(*outPath, doc, opts); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "homun svg: wrote %s\n", *outPath)
	return nil
}
