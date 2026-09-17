package prql

import "testing"

func BenchmarkParseCreateTable(b *testing.B) {
	input := `
create table users [
  id: int64 primary_key,
  name: string not_null,
  role: UserRole,
  location: Address
]
`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseDDL(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseCreateEnum(b *testing.B) {
	input := `create enum UserRole [ 'admin', 'member', 'guest' ]`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseDDL(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}
