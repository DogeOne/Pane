// Command connectd initializes or checks the local security store. Network
// listeners are started by the later daemon integration, never by default.
package main

import (
	"flag"
	"fmt"
	"os"

	"connect/daemon/internal/store"
)

func main() {
	path := flag.String("db", "", "path to the local identity database")
	id := flag.String("device-id", "", "stable local device ID")
	flag.Parse()
	if *path == "" || *id == "" {
		flag.Usage()
		return
	}
	db, err := store.Open(*path, *id)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Cannot open or initialize the protected identity store.")
		os.Exit(1)
	}
	fmt.Println(db.Identity().Fingerprint())
	if err := db.Close(); err != nil {
		os.Exit(1)
	}
}
