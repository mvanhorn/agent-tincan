package store

import (
	"context"
	"fmt"
	"sync"
	"time"
)

var fixtureImage = sync.OnceValues(func() ([]byte, error) {
	seed, err := Open(":memory:")
	if err != nil {
		return nil, err
	}
	defer seed.Close()

	conn, err := seed.DB().Conn(context.Background())
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	var image []byte
	err = conn.Raw(func(driver any) error {
		var err error
		image, err = driver.(interface{ Serialize() ([]byte, error) }).Serialize()
		return err
	})
	return image, err
})

// OpenTestFixture returns a private in-memory store for integration tests.
// Each store has its own copy of the empty, fully migrated database. Tests
// covering database startup, migrations, or persistence must use Open.
func OpenTestFixture() (*Store, error) {
	image, err := fixtureImage()
	if err != nil {
		return nil, fmt.Errorf("create fixture image: %w", err)
	}
	db, err := openSQLite(":memory:")
	if err != nil {
		return nil, err
	}
	conn, err := db.Conn(context.Background())
	if err == nil {
		err = conn.Raw(func(driver any) error {
			return driver.(interface{ Deserialize([]byte) error }).Deserialize(image)
		})
		conn.Close()
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("restore fixture image: %w", err)
	}
	return &Store{db: db, now: time.Now}, nil
}
