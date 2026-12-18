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
	demoFlag := fs.Bool("demo", false, "load built-in DST, linearizability, corpus, and disk demo traces")
	corpusDir := fs.String("corpus", "testdata/homun", "directory to scan for v1: *.replay corpus files")
	renderPNG := fs.String("render-png", "", "render all UI tabs offscreen to PNG files in this directory, then exit")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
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
			return err
		}
		doc.Corpus = homunui.LoadCorpusDir(*corpusDir)
	} else {
		doc = homunui.DemoDocument()
		if live := homunui.LoadCorpusDir(*corpusDir); len(live) > 0 {
			doc.Corpus = live
		}
	}

	if *renderPNG != "" {
		return homunui.RenderPNG(doc, *renderPNG)
	}
	return homunui.Run(doc)
}
