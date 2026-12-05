package main

import (
	"database/sql"

	"orders/orders"

	_ "modernc.org/sqlite"
)

func main() {
	d, err := sql.Open("sqlite", "orders.db")
	if err != nil {
		panic(err)
	}
	_ = orders.NewService(d)
}
