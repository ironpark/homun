package main

import (
	"errors"
	"flag"
	"fmt"
	"strings"

	homunui "github.com/ironpark/homun/cmd/homun/internal/ui"
)

func runUI(args []string) error {
	fs := flag.NewFlagSet("homun ui", flag.ContinueOnError)
	demoFlag := fs.Bool("demo", false, "load built-in DST, linearizability, corpus, disk, and concurrency demo traces")
	corpusDir := fs.String("corpus", "testdata/homun", "directory to scan for v1: *.replay corpus files")
	lang := fs.String("lang", "auto", "interface language (auto, en, ko, ja)")
	sourceRoot := fs.String("source-root", "", "project directory for Go source snippets at recorded file:line locations")
	renderPNG := fs.String("render-png", "", "render all UI tabs offscreen to PNG files in this directory, then exit")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	switch *lang {
	case "auto":
		*lang = homunui.SystemLanguage()
	case "en", "ko", "ja":
	default:
		return fmt.Errorf("homun ui: -lang must be auto, en, ko, or ja")
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("homun ui: expected at most 1 trace JSON file, got %d (%s)", fs.NArg(), strings.Join(fs.Args(), " "))
	}
	if *demoFlag && fs.NArg() > 0 {
		return fmt.Errorf("homun ui: -demo cannot be combined with trace file %q", fs.Arg(0))
	}

	var doc *homunui.Document
	if fs.NArg() == 1 && !*demoFlag {
		var err error
		doc, err = homunui.LoadFile(fs.Arg(0))
		if err != nil {
			return fmt.Errorf("homun ui: %w", err)
		}
		doc.Corpus = homunui.LoadCorpusDir(*corpusDir)
	} else {
		doc = homunui.DemoDocument()
		if live := homunui.LoadCorpusDir(*corpusDir); len(live) > 0 {
			doc.Corpus = live
		}
	}

	doc.Language = *lang
	if *sourceRoot != "" && fs.NArg() == 1 {
		if err := doc.LoadSources(*sourceRoot); err != nil {
			return fmt.Errorf("homun ui: source root: %w", err)
		}
	}
	if *renderPNG != "" {
		return homunui.RenderPNG(doc, *renderPNG)
	}
	return homunui.Run(doc)
}
