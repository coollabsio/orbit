// w5-w5c-seal prints the hex of an import token sealed with the server app key (ORBIT_APP_KEY), for the
// w5-w5c-prep.sh seed: an import row with a stored token, as `POST /imports/<source>` leaves it after Notion, Linear,
// Asana or Trello accepted the token.
//
//	ORBIT_APP_KEY=... go run ./server/tools/diffharness/scenarios/w5-w5c-seal TOKEN
package main

import (
	"fmt"
	"os"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: w5-w5c-seal TOKEN")
		os.Exit(2)
	}
	key, ok := config.ParseAppKey(os.Getenv("ORBIT_APP_KEY"))
	if !ok {
		fmt.Fprintln(os.Stderr, "ORBIT_APP_KEY is not a valid app key")
		os.Exit(2)
	}
	raw := [32]byte(key)
	sealed, err := secretbox.EncryptSecret(&raw, os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("%x\n", sealed)
}
