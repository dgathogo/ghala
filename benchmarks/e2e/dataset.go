package main

import (
	"fmt"
	"math/rand"
	"strings"
)

// station is one row of the synthetic catalog. It mirrors the Skiza stations
// table: a wide row whose text columns dominate, so a scan decodes far more than
// most queries read.
type station struct {
	UUID        string
	Name        string
	URL         string
	URLResolved string
	Homepage    string
	Tags        string
	Country     string
	CountryCode string
	Language    string
	Codec       string
	Bitrate     int
	Votes       int
	ClickCount  int
	ClickTrend  int
	LastCheckOK int
}

// generateStations builds n stations with a fixed seed, so every run and both
// engines see identical data. Tag, country, and language vocabularies are small
// and repeated, which is what makes the facet and group-by queries meaningful.
func generateStations(n int) []station {
	//nolint:gosec // deterministic synthetic data; not security-sensitive.
	rng := rand.New(rand.NewSource(42))
	tags := []string{
		"jazz", "news", "talk", "rock", "pop", "classical", "electronic",
		"hiphop", "country", "blues", "folk", "metal", "reggae", "soul", "latin",
	}
	countries := []string{"US", "GB", "DE", "FR", "JP", "BR", "CA", "AU", "IN", "ZA"}
	languages := []string{
		"english", "german", "french", "spanish", "japanese", "portuguese",
		"hindi", "zulu",
	}
	out := make([]station, n)
	for i := range n {
		t1 := tags[rng.Intn(len(tags))]
		t2 := tags[rng.Intn(len(tags))]
		t3 := tags[rng.Intn(len(tags))]
		out[i] = station{
			UUID:        fmt.Sprintf("uuid-%06d", i),
			Name:        fmt.Sprintf("Station %d %s FM", i, strings.ToUpper(t1[:1])+t1[1:]),
			URL:         fmt.Sprintf("http://stream.example.com/%d", i),
			URLResolved: fmt.Sprintf("http://stream.example.com/%d", i),
			Homepage:    fmt.Sprintf("http://example.com/%d", i),
			Tags:        t1 + "," + t2 + "," + t3,
			Country:     countries[rng.Intn(len(countries))],
			CountryCode: "XX",
			Language:    languages[rng.Intn(len(languages))],
			Codec:       "MP3",
			Bitrate:     128,
			Votes:       rng.Intn(1000),
			ClickCount:  rng.Intn(10000),
			ClickTrend:  rng.Intn(200) - 100,
			LastCheckOK: 1,
		}
	}
	return out
}

// sqliteSchema is the Skiza catalog schema as SQLite DDL. It is the reference
// the Ghala schema must match in shape (the FTS table and its triggers are
// SQLite-only and are omitted from the Ghala schema).
const sqliteSchema = `
CREATE TABLE stations (
    stationuuid TEXT PRIMARY KEY, name TEXT NOT NULL, url TEXT NOT NULL,
    url_resolved TEXT NOT NULL DEFAULT '', homepage TEXT NOT NULL DEFAULT '',
    favicon TEXT NOT NULL DEFAULT '', tags TEXT NOT NULL DEFAULT '',
    country TEXT NOT NULL DEFAULT '', countrycode TEXT NOT NULL DEFAULT '',
    language TEXT NOT NULL DEFAULT '', codec TEXT NOT NULL DEFAULT '',
    bitrate INTEGER NOT NULL DEFAULT 0, votes INTEGER NOT NULL DEFAULT 0,
    clickcount INTEGER NOT NULL DEFAULT 0, clicktrend INTEGER NOT NULL DEFAULT 0,
    lastcheckok INTEGER NOT NULL DEFAULT 0, lastchecktime TEXT,
    updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX idx_stations_country ON stations(country);
CREATE INDEX idx_stations_clickcount ON stations(clickcount DESC);
CREATE INDEX idx_stations_name_nocase ON stations(name COLLATE NOCASE);
CREATE TABLE station_tags (
    stationuuid TEXT NOT NULL REFERENCES stations(stationuuid) ON DELETE CASCADE,
    tag TEXT NOT NULL, PRIMARY KEY (stationuuid, tag)
) WITHOUT ROWID;
CREATE INDEX idx_station_tags_tag ON station_tags(tag);
CREATE TABLE station_languages (
    stationuuid TEXT NOT NULL REFERENCES stations(stationuuid) ON DELETE CASCADE,
    language TEXT NOT NULL, PRIMARY KEY (stationuuid, language)
) WITHOUT ROWID;
CREATE INDEX idx_station_languages_language ON station_languages(language);
CREATE TABLE history (
    id INTEGER PRIMARY KEY AUTOINCREMENT, stationuuid TEXT NOT NULL,
    played_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE UNIQUE INDEX idx_history_stationuuid ON history(stationuuid);
CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE blocks (
    stationuuid TEXT PRIMARY KEY,
    blocked_at TEXT NOT NULL DEFAULT (datetime('now')),
    reason TEXT NOT NULL DEFAULT ''
);
CREATE TABLE bench_scratch (
    id INTEGER PRIMARY KEY AUTOINCREMENT, stationuuid TEXT NOT NULL, n INTEGER NOT NULL
);
CREATE TABLE bench_upsert (
    id INTEGER PRIMARY KEY, k TEXT NOT NULL, v INTEGER NOT NULL
);
CREATE TABLE bench_docs (
    id INTEGER PRIMARY KEY, payload TEXT NOT NULL
);
CREATE TABLE bench_text_docs (
    id INTEGER PRIMARY KEY, payload TEXT NOT NULL
);
CREATE TABLE bench_overflow (
    id INTEGER PRIMARY KEY, payload TEXT NOT NULL
);
`

// enableFTS enables full-text and trigram index schemas and workloads.
const enableFTS = true

// ghalaSchema is the same schema in PRQL DDL.
const ghalaSchema = `
create table stations {
  stationuuid = text primary_key,
  name = text not_null,
  url = text not_null,
  url_resolved = text not_null default "",
  homepage = text not_null default "",
  favicon = text not_null default "",
  tags = text not_null default "",
  country = text not_null default "",
  countrycode = text not_null default "",
  language = text not_null default "",
  codec = text not_null default "",
  bitrate = int not_null default 0,
  votes = int not_null default 0,
  clickcount = int not_null default 0,
  clicktrend = int not_null default 0,
  lastcheckok = int not_null default 0,
  lastchecktime = timestamp,
  updated_at = timestamp not_null default date.now
}
create index idx_stations_country on stations { country }
create index idx_stations_clickcount on stations { clickcount }
create index idx_stations_name on stations { name }
create table station_tags {
  stationuuid = text not_null references stations(stationuuid) on delete cascade,
  tag = text not_null,
  primary_key {stationuuid, tag}
}
create index idx_station_tags_tag on station_tags { tag }
create table station_languages {
  stationuuid = text not_null references stations(stationuuid) on delete cascade,
  language = text not_null,
  primary_key {stationuuid, language}
}
create index idx_station_languages_language on station_languages { language }
create table history {
  id = int primary_key autoincrement,
  stationuuid = text not_null,
  played_at = timestamp not_null default date.now
}
create unique index idx_history_stationuuid on history { stationuuid }
create table settings { key = text primary_key, value = text not_null }
create table blocks {
  stationuuid = text primary_key,
  blocked_at = timestamp not_null default date.now,
  reason = text not_null default ""
}
create table bench_scratch {
  id = int primary_key autoincrement,
  stationuuid = text not_null,
  n = int not_null
}
create table bench_upsert {
  id = int primary_key,
  k = text not_null,
  v = int not_null
}
create table bench_docs {
  id = int primary_key,
  payload = json not_null
}
create table bench_text_docs {
  id = int primary_key,
  payload = text not_null
}
create table bench_overflow {
  id = int primary_key,
  payload = text not_null
}
create enum StationTier { bronze = 0, silver = 1, gold = 2 }
create type GeoPoint = { lat = float, lon = float }
create table bench_rich {
  id = int primary_key,
  tier = StationTier not_null,
  loc = GeoPoint not_null,
  raw = blob not_null,
  created = timestamp not_null default date.now
}
`

const ghalaFTSSchema = `
create table stations_fts {
  stationuuid = text primary_key,
  name = text not_null,
  tags = text not_null default ""
}
create text index idx_stations_fts on stations_fts { name, tags }
create text index idx_stations_tri on stations_fts { name, tags } tokenizer:trigram
`
