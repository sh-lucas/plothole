package main

import (
	"database/sql"

	"toy/bank"

	_ "modernc.org/sqlite"
)

func main() {
	d, err := sql.Open("sqlite", "toy.db")
	if err != nil {
		panic(err)
	}
	_ = bank.NewService(d)
}
