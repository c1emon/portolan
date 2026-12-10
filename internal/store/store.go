// Package store persists role state in a single-writer bbolt database.
package store

import (
	"encoding/json"
	"time"

	bolt "go.etcd.io/bbolt"
)

type DB struct{ *bolt.DB }

func Open(path string) (DB, error) {
	db, e := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	return DB{db}, e
}

var bucket = []byte("portolan-v1")

func (d DB) Load(key string, out any) error {
	return d.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)
		if b == nil {
			return nil
		}
		v := b.Get([]byte(key))
		if v == nil {
			return nil
		}
		return json.Unmarshal(v, out)
	})
}
func (d DB) Save(key string, v any) error {
	raw, e := json.Marshal(v)
	if e != nil {
		return e
	}
	return d.Update(func(tx *bolt.Tx) error {
		b, e := tx.CreateBucketIfNotExists(bucket)
		if e != nil {
			return e
		}
		return b.Put([]byte(key), raw)
	})
}
