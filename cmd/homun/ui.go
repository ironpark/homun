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
	demoFlag := fs.Bool("demo", false, "load built-in DST, linearizability, corpus, disk, concurrency, and explore demo traces")
	exploreReport := fs.String("explore", "", "load a homun explore report.json (homun.explore.v1) for baseline diff and trace triage")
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
	if *demoFlag && strings.TrimSpace(*exploreReport) != "" {
		return fmt.Errorf("homun ui: -demo cannot be combined with -explore %q", *exploreReport)
	}

	var doc *homunui.Document
	if expPath := strings.TrimSpace(*exploreReport); expPath != "" {
		rep, err := homunui.LoadExploreReport(expPath)
		if err != nil {
			return fmt.Errorf("homun ui: %w", err)
		}
		if fs.NArg() == 1 {
			doc, err = homunui.LoadFile(fs.Arg(0))
			if err != nil {
				return fmt.Errorf("homun ui: %w", err)
			}
		} else {
			doc = &homunui.Document{Source: expPath, SourcePath: rep.SourcePath}
			// Preload the first finding's trace when available so trace tabs are ready immediately.
			for _, f := range rep.Findings {
				if tp, rErr := homunui.ResolveFindingTracePath(rep, f); rErr == nil && tp != "" {
					if loaded, lErr := homunui.LoadFile(tp); lErr == nil {
						doc = loaded
						break
					}
				}
			}
		}
		doc.Explore = rep
		doc.ExplorePrimary = true
		doc.Corpus = homunui.LoadCorpusDir(*corpusDir)
	} else if fs.NArg() == 1 && !*demoFlag {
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
	if *sourceRoot != "" && (fs.NArg() == 1 || strings.TrimSpace(*exploreReport) != "") {
		if err := doc.LoadSources(*sourceRoot); err != nil {
			return fmt.Errorf("homun ui: source root: %w", err)
		}
	}
	if *renderPNG != "" {
		return homunui.RenderPNG(doc, *renderPNG)
	}
	return homunui.Run(doc)
}
