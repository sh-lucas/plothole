package main

import (
	"context"
	"database/sql"

	_ "modernc.org/sqlite"

	"rules/shop"
)

func main() {
	d, _ := sql.Open("sqlite", "rules.db")
	shop.New(d).Create(context.Background())
}
