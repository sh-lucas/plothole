package main

import (
	"database/sql"

	"refunds/shop"

	_ "modernc.org/sqlite"
)

func main() {
	d, err := sql.Open("sqlite", "refunds.db")
	if err != nil {
		panic(err)
	}
	s := shop.New(d)
	_, _, _ = shop.Route(s.Buy), shop.Route(s.Pay), shop.Route(s.Refund)
}
