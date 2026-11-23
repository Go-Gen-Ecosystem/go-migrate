// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package mongodb

import (
	"strings"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type commandProfile struct {
	fields   string
	validate func(bson.Raw) string
}

var commandProfiles = map[string]commandProfile{
	"insert":        {fields: "insert documents ordered", validate: validateInsert},
	"update":        {fields: "update updates ordered", validate: validateUpdateCommand},
	"delete":        {fields: "delete deletes ordered", validate: validateDelete},
	"create":        {fields: "create validator validationLevel validationAction collation", validate: validateCreate},
	"createIndexes": {fields: "createIndexes indexes", validate: validateIndexes},
}

func validateCommand(raw bson.Raw) string {
	elements, _ := raw.Elements()
	if len(elements) == 0 {
		return "command document is empty"
	}
	profile, ok := commandProfiles[elements[0].Key()]
	if !ok {
		return "unsupported command or command name is not the first field"
	}
	collection, ok := elements[0].Value().StringValueOK()
	if !ok || !applicationCollection(collection) {
		return "command requires a named, unprotected application collection"
	}
	if !allowedFields(raw, profile.fields) {
		return "unsupported or runner-owned command field"
	}
	if !optionalBooleanFields(raw, "ordered") {
		return "ordered must be a boolean"
	}
	return profile.validate(raw)
}

func validateInsert(raw bson.Raw) string {
	values, ok := documentArray(raw.Lookup("documents"))
	if !ok || len(values) == 0 {
		return "insert requires a nonempty documents array"
	}
	return ""
}

func validateUpdateCommand(raw bson.Raw) string {
	values, ok := documentArray(raw.Lookup("updates"))
	if !ok || len(values) == 0 {
		return "update requires a nonempty updates array"
	}
	for _, spec := range values {
		if !allowedFields(spec, "q u multi upsert collation arrayFilters hint sort") || !documentField(spec, "q") || !validUpdate(spec.Lookup("u")) {
			return "update specification requires explicit q and valid u with supported fields"
		}
		if !optionalBooleanFields(spec, "multi upsert") {
			return "update multi/upsert fields must be boolean"
		}
		if !optionalDocumentFields(spec, "collation sort") || !optionalHint(spec) {
			return "invalid update option type"
		}
		if value, err := spec.LookupErr("arrayFilters"); err == nil {
			if _, ok := documentArray(value); !ok {
				return "arrayFilters must contain documents"
			}
		}
	}
	return ""
}

func validateDelete(raw bson.Raw) string {
	values, ok := documentArray(raw.Lookup("deletes"))
	if !ok || len(values) == 0 {
		return "delete requires a nonempty deletes array"
	}
	for _, spec := range values {
		limit, ok := integer(spec.Lookup("limit"))
		if !allowedFields(spec, "q limit collation hint") || !documentField(spec, "q") || !ok || limit != 0 && limit != 1 || !optionalDocumentFields(spec, "collation") || !optionalHint(spec) {
			return "delete specification requires explicit q and integer limit 0 or 1 with supported fields"
		}
	}
	return ""
}

func validateCreate(raw bson.Raw) string {
	if !optionalDocumentFields(raw, "validator collation") {
		return "create validator/collation must be documents"
	}
	for _, option := range []struct{ field, allowed string }{{"validationLevel", "off strict moderate"}, {"validationAction", "error warn"}} {
		if value, err := raw.LookupErr(option.field); err == nil {
			text, ok := value.StringValueOK()
			if !ok || !wordIn(text, option.allowed) {
				return "invalid create validation option"
			}
		}
	}
	return ""
}

func validateIndexes(raw bson.Raw) string {
	values, ok := documentArray(raw.Lookup("indexes"))
	if !ok || len(values) == 0 {
		return "createIndexes requires a nonempty indexes array"
	}
	for _, spec := range values {
		if message := validateIndex(spec); message != "" {
			return message
		}
	}
	return ""
}

func validateIndex(spec bson.Raw) string {
	if !allowedFields(spec, "key name unique sparse hidden expireAfterSeconds partialFilterExpression collation wildcardProjection") || !documentField(spec, "key") {
		return "index specification requires ordered key document and name"
	}
	keys, _ := spec.Lookup("key").DocumentOK()
	if fields, _ := keys.Elements(); len(fields) == 0 {
		return "index key document is empty"
	}
	name, ok := spec.Lookup("name").StringValueOK()
	if !ok || name == "" || strings.ContainsRune(name, 0) {
		return "index requires a nonempty name"
	}
	if !optionalBooleanFields(spec, "unique sparse hidden") {
		return "index boolean option has invalid type"
	}
	if !optionalDocumentFields(spec, "partialFilterExpression collation wildcardProjection") {
		return "index document option has invalid type"
	}
	if value, err := spec.LookupErr("expireAfterSeconds"); err == nil {
		if n, ok := integer(value); !ok || n < 0 {
			return "expireAfterSeconds must be a nonnegative integer"
		}
	}
	return ""
}

func validUpdate(value bson.RawValue) bool {
	if doc, ok := value.DocumentOK(); ok {
		return validUpdateDocument(doc)
	}
	stages, ok := documentArray(value)
	if !ok || len(stages) == 0 {
		return false
	}
	for _, stage := range stages {
		elements, _ := stage.Elements()
		if len(elements) != 1 || !wordIn(elements[0].Key(), "$set $addFields $project $unset $replaceRoot $replaceWith") {
			return false
		}
	}
	return true
}

func validUpdateDocument(doc bson.Raw) bool {
	elements, _ := doc.Elements()
	if len(elements) == 0 {
		return true
	}
	operators := strings.HasPrefix(elements[0].Key(), "$")
	for _, element := range elements {
		if strings.HasPrefix(element.Key(), "$") != operators {
			return false
		}
		if operators {
			if !wordIn(element.Key(), "$set $unset $inc $mul $min $max $rename $setOnInsert $currentDate $addToSet $pop $pull $push $pullAll $bit") {
				return false
			}
			if _, ok := element.Value().DocumentOK(); !ok {
				return false
			}
		}
	}
	return true
}

func applicationCollection(name string) bool {
	lower := strings.ToLower(name)
	return name != "" && utf8.ValidString(name) && !strings.ContainsAny(name, "$\x00") && !strings.HasPrefix(lower, "system.") && !strings.HasPrefix(lower, "gomigrate_")
}

func wordIn(value, allowed string) bool {
	for word := range strings.SplitSeq(allowed, " ") {
		if value == word {
			return true
		}
	}
	return false
}
func allowedFields(raw bson.Raw, allowed string) bool {
	elements, _ := raw.Elements()
	for _, element := range elements {
		if !wordIn(element.Key(), allowed) {
			return false
		}
	}
	return true
}
func documentField(raw bson.Raw, key string) bool { _, ok := raw.Lookup(key).DocumentOK(); return ok }
func optionalDocumentFields(raw bson.Raw, fields string) bool {
	for field := range strings.SplitSeq(fields, " ") {
		if value, err := raw.LookupErr(field); err == nil {
			if _, ok := value.DocumentOK(); !ok {
				return false
			}
		}
	}
	return true
}
func optionalBooleanFields(raw bson.Raw, fields string) bool {
	for field := range strings.SplitSeq(fields, " ") {
		if value, err := raw.LookupErr(field); err == nil {
			if _, ok := value.BooleanOK(); !ok {
				return false
			}
		}
	}
	return true
}
func documentArray(value bson.RawValue) ([]bson.Raw, bool) {
	array, ok := value.ArrayOK()
	if !ok {
		return nil, false
	}
	values, err := array.Values()
	if err != nil {
		return nil, false
	}
	result := make([]bson.Raw, len(values))
	for i, value := range values {
		doc, ok := value.DocumentOK()
		if !ok {
			return nil, false
		}
		result[i] = doc
	}
	return result, true
}
func integer(value bson.RawValue) (int64, bool) {
	if n, ok := value.Int32OK(); ok {
		return int64(n), true
	}
	return value.Int64OK()
}
func optionalHint(raw bson.Raw) bool {
	value, err := raw.LookupErr("hint")
	if err != nil {
		return true
	}
	if _, ok := value.DocumentOK(); ok {
		return true
	}
	_, ok := value.StringValueOK()
	return ok
}
