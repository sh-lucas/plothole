package main

import (
	"context"
	"database/sql"
	"log"

	_ "modernc.org/sqlite"

	"faults/shop"
)

func main() {
	d, err := sql.Open("sqlite", "faults.db")
	if err != nil {
		log.Fatal(err)
	}
	if err := shop.New(d).Open(context.Background()); err != nil {
		log.Fatal(err)
	}
}
