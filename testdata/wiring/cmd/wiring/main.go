package main

import (
	"context"
	"database/sql"
	"log"

	_ "modernc.org/sqlite"

	"wiring/adapters"
	"wiring/svc"
)

func main() {
	d, err := sql.Open("sqlite", "wiring.db")
	if err != nil {
		log.Fatal(err)
	}
	if err := svc.NewPorted(adapters.NewStore(d)).Add(context.Background()); err != nil {
		log.Fatal(err)
	}
}
