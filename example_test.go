package ghala_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"ghala.dev"
)

func ExampleOpen() {
	ctx := context.Background()
	d, err := ghala.Open(":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table notes { id = int primary_key autoincrement, body = text not_null }
		insert notes [{ body = "hello" }, { body = "world" }]
	`); err != nil {
		log.Fatal(err)
	}

	rows, err := d.Query(ctx, `from notes | sort id | select { id, body }`)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id int64
		var body string
		if err := rows.Scan(&id, &body); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("%d: %s\n", id, body)
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
	// Output:
	// 1: hello
	// 2: world
}

func ExampleRows_ScanStruct() {
	type item struct {
		ID    int64   `ghala:"id"`
		Name  string  `ghala:"name"`
		Price float64 `ghala:"price"`
	}

	ctx := context.Background()
	d, err := ghala.Open(":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table catalog { id = int primary_key, name = text not_null, price = float not_null }
		insert catalog [{ id = 1, name = "tea", price = 4.5 }, { id = 2, name = "coffee", price = 6.25 }]
	`); err != nil {
		log.Fatal(err)
	}

	rows, err := d.Query(ctx, `from catalog | sort id | select { id, name, price }`)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var it item
		if err := rows.ScanStruct(&it); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("%d %s %.2f\n", it.ID, it.Name, it.Price)
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
	// Output:
	// 1 tea 4.50
	// 2 coffee 6.25
}

func ExampleDB_View() {
	ctx := context.Background()
	d, err := ghala.Open(":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table counters { name = text primary_key, n = int not_null }
		insert counters [{ name = "hits", n = 42 }]
	`); err != nil {
		log.Fatal(err)
	}

	var total int64
	if err := d.View(ctx, func(rtx *ghala.ReadTx) error {
		return rtx.QueryRow(ctx, `from counters | filter name == "hits" | select { n }`).Scan(&total)
	}); err != nil {
		log.Fatal(err)
	}
	fmt.Println(total)
	// Output:
	// 42
}

func ExampleDB_Update() {
	ctx := context.Background()
	d, err := ghala.Open(":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table accounts { id = int primary_key, balance = int not_null }
		insert accounts [{ id = 1, balance = 100 }, { id = 2, balance = 25 }]
	`); err != nil {
		log.Fatal(err)
	}

	if err := d.Update(ctx, func(wtx *ghala.WriteTx) error {
		if _, err := wtx.Exec(ctx, `from accounts | filter id == 1 | update { balance = balance - 30 }`); err != nil {
			return err
		}
		_, err := wtx.Exec(ctx, `from accounts | filter id == 2 | update { balance = balance + 30 }`)
		return err
	}); err != nil {
		log.Fatal(err)
	}

	rows, err := d.Query(ctx, `from accounts | sort id | select { id, balance }`)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id, balance int64
		if err := rows.Scan(&id, &balance); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("%d:%d\n", id, balance)
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
	// Output:
	// 1:70
	// 2:55
}

func ExampleWithEncryption() {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "ghala-example-*")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	dbPath := filepath.Join(dir, "vault.ghala")

	d, err := ghala.Open(dbPath, ghala.WithEncryption(key))
	if err != nil {
		log.Fatal(err)
	}
	if _, err := d.Exec(ctx, `
		create table secrets { id = int primary_key, val = text not_null }
		insert secrets [{ id = 1, val = "sealed" }]
	`); err != nil {
		_ = d.Close()
		log.Fatal(err)
	}
	if err := d.Close(); err != nil {
		log.Fatal(err)
	}

	ro, err := ghala.Open(dbPath, ghala.WithEncryption(key), ghala.WithReadOnly(true))
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = ro.Close() }()

	var val string
	if err := ro.QueryRow(ctx, `from secrets | filter id == 1 | select { val }`).Scan(&val); err != nil {
		log.Fatal(err)
	}
	fmt.Println(val)
	// Output:
	// sealed
}

func ExampleDB_SQLDB() {
	ctx := context.Background()
	d, err := ghala.Open(":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	sqlDB := d.SQLDB()
	if _, err := sqlDB.ExecContext(ctx, `
		create table tasks { id = int primary_key autoincrement, title = text not_null }
		insert tasks [{ title = "ship v1" }]
	`); err != nil {
		log.Fatal(err)
	}

	var id int64
	var title string
	if err := sqlDB.QueryRowContext(ctx, `from tasks | filter id == $1 | select { id, title }`, 1).
		Scan(&id, &title); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%d: %s\n", id, title)
	// Output:
	// 1: ship v1
}

func ExampleWithTraceHooks() {
	ctx := context.Background()
	var events int
	d, err := ghala.Open(
		":memory:",
		ghala.WithTraceHooks(ghala.TraceHooks{
			OnQueryDone: func(_ context.Context, info ghala.QueryDoneInfo) {
				if info.Err == nil && info.Rows > 0 {
					events++
				}
			},
		}),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table pings { id = int primary_key }
		insert pings [{ id = 1 }, { id = 2 }]
	`); err != nil {
		log.Fatal(err)
	}

	var count int64
	if err := d.QueryRow(ctx, `from pings | aggregate { n = count id }`).Scan(&count); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("count=%d traced=%d\n", count, events)
	// Output:
	// count=2 traced=1
}

func ExampleDB_Explain() {
	ctx := context.Background()
	d, err := ghala.Open(":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table users { id = int primary_key, name = text not_null }
		insert users [{ id = 1, name = "ada" }]
	`); err != nil {
		log.Fatal(err)
	}

	rep, err := d.Explain(ctx, `from users | filter id == $1 | select { name }`,
		ghala.WithExplainAnalyze(true),
		ghala.WithExplainArgs(1),
	)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("analyze=%t rows_out=%d\n", rep.Analyze, rep.Plan.Stats.RowsOut)
	// Output:
	// analyze=true rows_out=1
}

func ExampleDB_StorageStats() {
	ctx := context.Background()
	d, err := ghala.Open(":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table docs { id = int primary_key, body = text not_null }
		insert docs [{ id = 1, body = "indexed" }]
	`); err != nil {
		log.Fatal(err)
	}

	stats, err := d.StorageStats(ctx, ghala.WithIncludeToast(false))
	if err != nil {
		log.Fatal(err)
	}
	for _, s := range stats {
		fmt.Printf("%s:%s pages>=1:%t\n", s.ObjectName, s.Kind, s.PageCount >= 1)
	}
	// Output:
	// docs:table pages>=1:true
}
