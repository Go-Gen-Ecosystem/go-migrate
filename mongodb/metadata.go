// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package mongodb

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// create can succeed for an existing namespace on some server versions. It is
// never used as an ownership signal: inspect options, indexes and contents
// before adding the permanent coordinator to this reserved namespace.
func (r *Runner) prepareMetadata(ctx context.Context) (bool, error) {
	if err := r.inspectCollection(ctx); err != nil {
		return false, err
	}
	if err := r.inspectIndexes(ctx); err != nil {
		return false, err
	}
	raw, err := r.history.FindOne(ctx, bson.D{{Key: "_id", Value: coordinatorKey}}).Raw()
	if err == nil {
		_, err = decodeCoordinator(raw)
		return true, err
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return false, errors.Join(ErrControlState, redactMongoError(ctx, err))
	}
	err = r.history.FindOne(ctx, bson.D{}).Err()
	if err == nil {
		// A legitimate concurrent initializer can install the permanent
		// coordinator between the first lookup and the emptiness check.
		raw, err := r.history.FindOne(ctx, bson.D{{Key: "_id", Value: coordinatorKey}}).Raw()
		if err == nil {
			_, err = decodeCoordinator(raw)
			return true, err
		}
		if !errors.Is(err, mongo.ErrNoDocuments) {
			return false, errors.Join(ErrControlState, redactMongoError(ctx, err))
		}
		return false, ErrControlState
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return false, errors.Join(ErrControlState, redactMongoError(ctx, err))
	}
	return false, nil
}

func (r *Runner) inspectCollection(ctx context.Context) error {
	cursor, err := r.db.ListCollections(ctx, bson.D{{Key: "name", Value: historyCollection}}, options.ListCollections().SetNameOnly(false))
	if err != nil {
		return errors.Join(ErrControlState, redactMongoError(ctx, err))
	}
	defer closeMetadataCursor(ctx, cursor)
	if !cursor.Next(ctx) {
		if err := cursor.Err(); err != nil {
			return errors.Join(ErrControlState, redactMongoError(ctx, err))
		}
		return ErrControlState
	}
	if !compatibleCollection(cursor.Current) {
		return ErrControlState
	}
	if cursor.Next(ctx) {
		return ErrControlState
	}
	if err := cursor.Err(); err != nil {
		return errors.Join(ErrControlState, redactMongoError(ctx, err))
	}
	return nil
}

func compatibleCollection(raw bson.Raw) bool {
	if _, ok := metadataElements(raw); !ok {
		return false
	}
	name, named := raw.Lookup("name").StringValueOK()
	kind, typed := raw.Lookup("type").StringValueOK()
	if !named || name != historyCollection || !typed || kind != "collection" {
		return false
	}
	options, ok := raw.Lookup("options").DocumentOK()
	if !ok {
		return false
	}
	fields, ok := metadataElements(options)
	if !ok {
		return false
	}
	if len(fields) > 1 || len(fields) == 1 && (fields[0].Key() != "collation" || !simpleCollation(fields[0].Value())) {
		return false
	}
	info, ok := raw.Lookup("info").DocumentOK()
	if !ok {
		return false
	}
	if _, ok := metadataElements(info); !ok {
		return false
	}
	readOnly, ok := info.Lookup("readOnly").BooleanOK()
	if !ok || readOnly {
		return false
	}
	subtype, uuid, ok := info.Lookup("uuid").BinaryOK()
	return ok && subtype == 4 && len(uuid) == 16
}

func (r *Runner) inspectIndexes(ctx context.Context) error {
	cursor, err := r.history.Indexes().List(ctx)
	if err != nil {
		return errors.Join(ErrControlState, redactMongoError(ctx, err))
	}
	defer closeMetadataCursor(ctx, cursor)
	count := 0
	for cursor.Next(ctx) {
		count++
		if count != 1 || !compatibleIDIndex(cursor.Current, r.db.Name()+"."+historyCollection) {
			return ErrControlState
		}
	}
	if err := cursor.Err(); err != nil {
		return errors.Join(ErrControlState, redactMongoError(ctx, err))
	}
	if count != 1 {
		return ErrControlState
	}
	return nil
}

func compatibleIDIndex(raw bson.Raw, namespace string) bool {
	fields, ok := metadataElements(raw)
	if !ok {
		return false
	}
	name, named := raw.Lookup("name").StringValueOK()
	version, versioned := integer(raw.Lookup("v"))
	if !named || name != "_id_" || !versioned || version < 1 || version > 2 {
		return false
	}
	key, ok := raw.Lookup("key").DocumentOK()
	if !ok {
		return false
	}
	keys, ok := metadataElements(key)
	if !ok || len(keys) != 1 || keys[0].Key() != "_id" {
		return false
	}
	direction, ok := integer(keys[0].Value())
	if !ok || direction != 1 {
		return false
	}
	for _, field := range fields {
		switch field.Key() {
		case "name", "v", "key":
		case "ns":
			value, ok := field.Value().StringValueOK()
			if !ok || value != namespace {
				return false
			}
		case "unique":
			value, ok := field.Value().BooleanOK()
			if !ok || !value {
				return false
			}
		case "collation":
			if !simpleCollation(field.Value()) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func simpleCollation(value bson.RawValue) bool {
	doc, ok := value.DocumentOK()
	if !ok {
		return false
	}
	fields, ok := metadataElements(doc)
	if !ok || len(fields) != 1 || fields[0].Key() != "locale" {
		return false
	}
	locale, ok := fields[0].Value().StringValueOK()
	return ok && locale == "simple"
}

func metadataElements(raw bson.Raw) ([]bson.RawElement, bool) {
	fields, err := raw.Elements()
	if err != nil {
		return nil, false
	}
	seen := make(map[string]bool, len(fields))
	for _, field := range fields {
		if seen[field.Key()] {
			return nil, false
		}
		seen[field.Key()] = true
	}
	return fields, true
}

func closeMetadataCursor(ctx context.Context, cursor *mongo.Cursor) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = cursor.Close(cleanup)
}
