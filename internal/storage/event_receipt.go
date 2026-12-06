package storage

import (
	"bytes"
	"errors"
	"io"

	"github.com/futureq-io/futureq/pkg/utils"
)

const eventReceiptPrefix = "metadata/event-receipt/"

// EventReceiptKey addresses the mutable receipt after its first update.
func EventReceiptKey(key []byte) []byte {
	return append([]byte(eventReceiptPrefix), key...)
}

func eventReceiptOwner(key []byte) []byte {
	if len(key) == len(eventReceiptPrefix)+utils.EventKeySize && bytes.HasPrefix(key, []byte(eventReceiptPrefix)) {
		return key[len(eventReceiptPrefix):]
	}
	return nil
}

type Getter interface {
	Get(key []byte) ([]byte, io.Closer, error)
}

// ReadEventReceipt returns an owned override, or nil while the publish receipt
// is still current.
func ReadEventReceipt(db Getter, key []byte) ([]byte, error) {
	value, closer, err := db.Get(EventReceiptKey(key))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closer.Close() //nolint:errcheck
	return bytes.Clone(value), nil
}

// IteratorGetter uses the iterator's read view for a related point lookup
// when the engine exposes it.
func IteratorGetter(db Getter, iter Iterator) Getter {
	if getter, ok := iter.(Getter); ok {
		return getter
	}
	return db
}
