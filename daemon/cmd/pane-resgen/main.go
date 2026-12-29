// Command pane-resgen creates the Pane icon and Windows amd64 resource objects.
package main

import (
	"flag"
	"log"
	"os"

	"pane/daemon/internal/winres"
)

func main() {
	var m winres.Metadata
	flag.StringVar(&m.Version, "version", "1.2.0", "three or four part version")
	flag.StringVar(&m.Description, "desc", "", "file description")
	flag.StringVar(&m.InternalName, "internal", "", "internal name")
	flag.StringVar(&m.OriginalFilename, "original", "", "original filename")
	ico := flag.String("ico", "internal/desktop/pane.ico", "PNG icon directory")
	out := flag.String("out", "", "output .syso")
	generate := flag.Bool("generate-icon", false, "regenerate the Pane icon at -ico")
	flag.Parse()
	if *generate {
		icon, err := winres.PaneIcon()
		if err != nil {
			log.Fatal(err)
		}
		if err = os.WriteFile(*ico, icon, 0644); err != nil {
			log.Fatal(err)
		}
		if *out == "" {
			return
		}
	}
	if *out == "" {
		log.Fatal("missing -out")
	}
	icon, err := os.ReadFile(*ico)
	if err != nil {
		log.Fatal(err)
	}
	obj, err := winres.Generate(icon, m)
	if err != nil {
		log.Fatal(err)
	}
	if err = os.WriteFile(*out, obj, 0644); err != nil {
		log.Fatal(err)
	}
}
