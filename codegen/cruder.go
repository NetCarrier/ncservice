package codegen

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/NetCarrier/ncservice"
	"github.com/freeconf/yang/meta"
	"github.com/freeconf/yang/parser"
	"github.com/freeconf/yang/source"
	"github.com/freeconf/yang/val"
	"github.com/stoewer/go-strcase"
)

// cruder helps generate CRUD code based on YANG definitions
type Cruder struct {
	Options CrudOptions
	Enums   map[string]Enum
	Entries []crudItem
	Index   map[string]crudItem
	rootDef *meta.Module
	// notNullCols holds the "table.column" names whose column can't hold NULL, from the
	// NotNullColumns file. nil means there's no file.
	notNullCols map[string]bool
}

func NewCruder(opts CrudOptions) *Cruder {
	return &Cruder{
		Options: opts,
		Enums:   make(map[string]Enum),
	}
}

type CrudOptions struct {
	YangPath   string
	YangModule string
	Entries    []CrudOptionsEntry
	SnakeCase  bool
	// NotNullColumns is the JSON file (see NotNullColumns) listing the columns that can't
	// hold NULL, so their nullable leaves get no clear flag. Without one, every updateable
	// x:nullable leaf gets a flag.
	NotNullColumns string
}

type CrudOptionsEntry struct {
	Table       string
	Ydef        string
	EmbedStruct string
	Criteria    []string
}

type crudItem struct {
	opts       CrudOptionsEntry
	Parent     *Cruder
	Def        *meta.List
	fields     []crudField
	containers []crudContainer
}

// NotNullColumns maps each table to its columns that can't hold NULL, as kept in the
// CrudOptions.NotNullColumns file. A nullable leaf on one of them gets no clear flag (see
// IsClearable). It's read from the database by WriteNotNullColumns and checked in, so
// generating code needs no database schema.
type NotNullColumns map[string][]string

// WriteNotNullColumns reads, for every table in opts, the columns the database says can't
// hold NULL, and writes them to the opts.NotNullColumns file. A table in more than one
// schema counts as NOT NULL where any of them says so. A table the database doesn't have
// (e.g. a Mongo collection) is left out.
func WriteNotNullColumns(db *sql.DB, opts CrudOptions) error {
	if opts.NotNullColumns == "" {
		return errors.New("WriteNotNullColumns: crud options have no notNullColumns file")
	}
	var tables []any
	for _, e := range opts.Entries {
		tables = append(tables, e.Table)
	}
	if len(tables) == 0 {
		return errors.New("WriteNotNullColumns: crud options have no tables")
	}
	rows, err := db.Query(`SELECT DISTINCT TABLE_NAME, COLUMN_NAME FROM information_schema.COLUMNS
		WHERE IS_NULLABLE = 'NO'
		AND TABLE_SCHEMA NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')
		AND TABLE_NAME IN (?`+strings.Repeat(", ?", len(tables)-1)+`)`, tables...)
	if err != nil {
		return fmt.Errorf("reading NOT NULL columns: %w", err)
	}
	defer rows.Close()
	cols := make(NotNullColumns)
	for rows.Next() {
		var table, col string
		if err := rows.Scan(&table, &col); err != nil {
			return fmt.Errorf("reading NOT NULL columns: %w", err)
		}
		cols[table] = append(cols[table], col)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading NOT NULL columns: %w", err)
	}
	if len(cols) == 0 {
		return errors.New("WriteNotNullColumns: the database has none of the tables; is its schema loaded?")
	}
	for _, c := range cols {
		slices.Sort(c)
	}
	data, err := json.MarshalIndent(cols, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(opts.NotNullColumns, append(data, '\n'), 0666)
}

// readNotNullColumns loads the opts.NotNullColumns file, when there is one.
func (c *Cruder) readNotNullColumns() error {
	c.notNullCols = nil
	if c.Options.NotNullColumns == "" {
		return nil
	}
	data, err := os.ReadFile(c.Options.NotNullColumns)
	if err != nil {
		return fmt.Errorf("reading NOT NULL columns: %w (write it with WriteNotNullColumns)", err)
	}
	var cols NotNullColumns
	if err := json.Unmarshal(data, &cols); err != nil {
		return fmt.Errorf("reading NOT NULL columns from %s: %w", c.Options.NotNullColumns, err)
	}
	c.notNullCols = make(map[string]bool)
	for table, tcols := range cols {
		for _, col := range tcols {
			c.notNullCols[table+"."+col] = true
		}
	}
	return nil
}

// columnNotNull reports whether this column can't hold NULL. A table the
// NotNullColumns file doesn't list (e.g. a Mongo collection) says nothing.
func (c *Cruder) columnNotNull(table, col string) bool {
	return c.notNullCols[table+"."+col]
}

func (c *Cruder) Run(opts CrudOptions) error {
	c.Options = opts
	if err := c.readNotNullColumns(); err != nil {
		return err
	}
	ypath := source.Path(c.Options.YangPath)
	m, err := parser.LoadModule(ypath, c.Options.YangModule)
	if err != nil {
		return err
	}
	return c.read(m)
}

// TargetField finds the field definition for the given path. Useful for
// leafRefs that point to another definition.
func (c *Cruder) resolveFieldPath(target meta.Leafable) crudField {
	for _, i := range c.Entries {
		for _, f := range i.fields {
			if f.Def == target {
				return f
			}
		}
	}
	panic(fmt.Sprintf("crud item not found: %s", target))
}

func (c *Cruder) read(m *meta.Module) error {
	c.Enums = make(map[string]Enum)
	c.rootDef = m
	for _, e := range c.Options.Entries {
		entry := crudItem{
			opts:   e,
			Parent: c,
		}
		var valid bool
		entry.Def, valid = meta.Find(m, e.Ydef).(*meta.List)
		if !valid {
			return fmt.Errorf("invalid YANG definition: %s", e.Ydef)
		}
		for _, def := range entry.Def.DataDefinitions() {
			switch d := def.(type) {
			case meta.Leafable:
				entry.fields = append(entry.fields, crudField{
					Parent: entry,
					Def:    d,
				})
			case *meta.Container:
				cont, err := newCrudContainer(entry, entry.Struct(), d)
				if err != nil {
					return err
				}
				entry.containers = append(entry.containers, cont)
			default:
				return fmt.Errorf("list %q: %q is not supported, only leaf, leaf-list and container", e.Ydef, def.Ident())
			}
		}

		c.Entries = append(c.Entries, entry)
	}
	if err := c.checkNestedStructNames(); err != nil {
		return err
	}

	c.Index = make(map[string]crudItem, len(c.Entries))
	for _, e := range c.Entries {
		c.Index[e.Struct()] = e
	}

	return nil
}

func YangRange(r *meta.RangeEntry) string {
	min := int64(-1)
	max := int64(-1)
	exact := int64(-1)
	if !r.Exact.Empty() {
		exact = *r.Exact.Integer()
	}
	if !r.Min.Empty() {
		min = *r.Min.Integer()
	}
	if !r.Max.Empty() {
		max = *r.Max.Integer()
	}
	return fmt.Sprintf("%d, %d, %d", exact, min, max)
}

const (
	FieldCritNoKeys     = "nokeys"     // list def does not designate it as a key
	FieldCritKeys       = "keys"       // list def designates it as a key, only keys
	FieldCritUpdateable = "updateable" // fields that can be sent when updating object (sans keys)
	FieldCritCreateable = "createable" // fields that can be sent when creating object (sans keys unless keys are marked createble)
	FieldCritSearchable = "searchable" // nosearch is missing
)

func (f crudField) EnumTag() string {
	if f.Def.Type().Format() != val.FmtEnum {
		return ""
	}
	enums := f.Def.Type().Enums()
	options := make([]string, len(enums))
	for i, e := range enums {
		options[i] = e.Ident()
	}
	return fmt.Sprintf(` enum:"%s"`, strings.Join(options, ","))
}

func (f crudField) GormTags() string {
	c := f.Col()
	if c == "-" {
		return c
	}
	tags := []string{
		"column:" + c,
	}
	if f.IsKey() {
		tags = append(tags, "primaryKey")
	}
	ser := getExtension(f.Def, "serializer", "")
	if ser != "" {
		tags = append(tags, "serializer:"+ser)
	}
	if f.DefaultValue() != nil {
		tags = append(tags, "default:"+*f.DefaultValue())
	}
	scope := getExtension(f.Def, "dbscope", "")
	if scope != "" {
		switch scope {
		case "readonly":
			tags = append(tags, "<-")
		case "writeonly":
			tags = append(tags, "->")
		case "ignore":
			tags = append(tags, "-")
		}
	} else if hasExtension(f.Def, "table") {
		// advanced gorm tag to mark as read only. this is different than
		// read-only from users perspective where we write it to db, just user
		// cannot control the value.
		tags = append(tags, "->")
	}
	return strings.Join(tags, ";")
}

func appendSentance(s string, sentence string) string {
	if s == "" {
		return sentence
	}
	return s + ". " + sentence
}

func (f crudField) JsonSchemaTag() string {
	return f.JsonSchemaTagFor("")
}

// JsonSchemaTagFor is JsonSchemaTag for a struct of the given type (create, update,
// search or read). On update, a field with a clear flag says how to clear it.
func (f crudField) JsonSchemaTagFor(typ string) string {
	desc := f.Description()
	if f.isEnum() {
		desc = appendSentance(desc, "Allowed values: "+strings.Join(f.getEnumValuesAsStrings(), ", "))
	}
	if typ == "update" && f.IsClearable() {
		how := fmt.Sprintf("On update, leave it out to keep the current value; to clear it, send %s true instead.", f.ClearJsonName())
		if f.DefaultValue() != nil {
			how = fmt.Sprintf("On update, leave it out to keep the current value; to reset it to its default, send %s true.", f.ClearJsonName())
		}
		if f.isList() {
			how = fmt.Sprintf("On update, leave it out to keep the current list; to remove every entry, send %s true instead ([] is refused).", f.ClearJsonName())
		}
		desc = appendSentance(strings.TrimSuffix(desc, "."), how)
	}
	if desc != "" {
		desc = fmt.Sprintf(` jsonschema:"%s"`, desc)
	}
	return desc
}

// IsClearable reports whether an update gets a clear flag for this field: a bool,
// Clear<Name>, that clears it. Every updateable leaf-list gets one, and so does every
// updateable x:nullable leaf whose column can hold NULL, so a field is cleared only on
// purpose: null and a left-out field both keep the current value, and [] on a list is
// refused. A list that must keep entries (min-elements) gets none, nor does a mandatory
// leaf, a leaf whose column is NOT NULL (see NotNullColumns), a leaf that
// isn't a column of its own table, or a field that opts out with x:noClear because it's
// cleared some other way.
// The update struct's template adds the flag after the field:
//
//	{{- if .IsClearable }}
//	    {{ .ClearName }} *bool `json:"{{ .ClearJsonName }},omitempty" gorm:"-" {{ .ClearTag }} binding:"omitempty"{{ .ClearJsonSchemaTag }}`
//	{{- end }}
//
// and ncservice.UpdateValues applies it: a list becomes empty, and a leaf goes back to its
// default, or NULL when it has none.
func (f crudField) IsClearable() bool {
	if f.nested || !f.IsUpdateable() || hasExtension(f.Def, "noClear") {
		return false
	}
	switch def := f.Def.(type) {
	case *meta.LeafList:
		return def.MinElements() == 0
	case *meta.Leaf:
		return f.IsNullable() && !def.Mandatory() && f.isOwnColumn() &&
			!f.Parent.Parent.columnNotNull(f.Parent.opts.Table, f.Col())
	}
	return false
}

// isOwnColumn reports whether the field is a column of its own table that updates write:
// not x:dbscope ignore or readonly, nor a column read from another table (x:table).
func (f crudField) isOwnColumn() bool {
	switch getExtension(f.Def, "dbscope", "") {
	case "ignore", "readonly":
		return false
	}
	return f.Col() != "-" && !hasExtension(f.Def, "table")
}

func (f crudField) isList() bool {
	_, isLeafList := f.Def.(*meta.LeafList)
	return isLeafList
}

// ClearName is the Go name of the field's clear flag.
func (f crudField) ClearName() string {
	return "Clear" + f.Name()
}

// ClearJsonName is the name callers send the field's clear flag as.
func (f crudField) ClearJsonName() string {
	return strcase.LowerCamelCase(f.ClearName())
}

// ClearTag pairs the clear flag with its field for ncservice.UpdateValues.
func (f crudField) ClearTag() string {
	return fmt.Sprintf(`%s:"%s"`, ncservice.ClearTag, f.Name())
}

// ClearDescription describes the field's clear flag: x:clearDescription on the field
// when it has one, otherwise a general sentence.
func (f crudField) ClearDescription() string {
	name := strcase.LowerCamelCase(f.Name())
	general := fmt.Sprintf("Set true on update to clear %s, leaving %s out.", name, name)
	if f.DefaultValue() != nil {
		general = fmt.Sprintf("Set true on update to reset %s to its default, leaving %s out.", name, name)
	}
	if f.isList() {
		general = fmt.Sprintf("Set true on update to remove every entry from %s, leaving %s out.", name, name)
	}
	return getExtension(f.Def, "clearDescription", general)
}

func (f crudField) ClearJsonSchemaTag() string {
	return fmt.Sprintf(` jsonschema:"%s"`, f.ClearDescription())
}

func (f crudField) JsonTags(typ string) string {
	// check if valid under context, otherwise empty
	if typ == "read" && !f.IsReadable() {
		return "-"
	}
	if f.IsApiHidden() {
		return "-"
	}

	tags := strcase.LowerCamelCase(f.Name())
	if f.Optional(typ) {
		return tags + ",omitempty"
	}

	return tags
}

func (f crudField) BsonTags(typ string) string {
	// check if valid under context, otherwise empty
	if typ == "read" && !f.IsReadable() {
		return "-"
	}

	tags := strcase.LowerCamelCase(f.Name())
	if hasExtension(f.Def, "col") {
		// pre-existing Mongo collections (e.g. ones that started life alongside a
		// legacy SQL schema) commonly use the same non-camelCase document keys as
		// their x:col-mapped SQL column, which can differ arbitrarily from the
		// field's own name (not just casing) - respect that override here too,
		// same as GormTags() does via Col(), rather than assuming bson key ==
		// json key the way a Mongo-native-from-day-one collection would.
		tags = getExtension(f.Def, "col", tags)
	}
	if f.Optional(typ) {
		return tags + ",omitempty"
	}

	return tags
}

func (f crudField) ShowTag() string {
	if hasExtension(f.Def, "showFull") {
		return ` show:"full"`
	}
	return ""
}

func (f crudField) Optional(typ string) bool {
	if typ == "search" {
		// criteria, everything should be optional
		return true
	}
	// for key is not automatically generated, we must include it in the creation process
	if typ == "create" && f.IsKey() {
		return false
	}
	rt := f.GoRawType()
	return f.IsNullable() ||
		typ == "update" ||
		(typ == "create" && rt == "bool") || // the premise that bool default to false when not passed in
		strings.HasPrefix(rt, "[]") ||
		strings.HasPrefix(rt, "*") || // arrays are like ptrs
		f.DefaultValue() != nil
}

func (f crudField) BindingTags(typ string) string {
	tags := []string{}
	if f.Optional(typ) {
		tags = append(tags, "omitempty")
	} else {
		tags = append(tags, "required")
	}
	if f.isEnum() {
		// Add oneof tag for validation
		oneofValues := strings.Join(f.getEnumValuesAsStrings(), " ")
		tags = append(tags, fmt.Sprintf("oneof=%v", oneofValues))
	}
	return strings.Join(tags, ",")
}

func (f crudField) getEnumValuesAsStrings() []string {
	values := []string{}
	for _, val := range f.getEnumValues() {
		if val.Parent.GoType() == "string" {
			values = append(values, fmt.Sprintf("'%s'", val.Value()))
		} else {
			values = append(values, fmt.Sprintf("%d", val.Def.Value()))
		}
	}
	return values
}

func (v crudItem) EmbedStruct() string {
	return v.opts.EmbedStruct
}

// EmbedTags returns the struct tag to apply to the EmbedStruct field, if any.
// Mongo-backed models need bson:",inline" on the embed - unlike encoding/json, the
// mongo driver nests an anonymous struct field under its own key by default, so
// inline is required to flatten it into the parent document. SQL-backed models
// need no tag since GORM already flattens anonymous embeds without one.
func (v crudItem) EmbedTags() string {
	if v.HasCollection() {
		return `bson:",inline"`
	}
	return ""
}

func (v crudItem) Fields(crit ...string) []crudField {
	var out []crudField
	for _, f := range v.fields {
		for _, c := range crit {
			if c == FieldCritKeys && !f.IsKey() {
				goto skip
			}
			if c == FieldCritNoKeys && f.IsKey() {
				goto skip
			}
			if c == FieldCritUpdateable && !f.IsUpdateable() {
				goto skip
			}
			if c == FieldCritCreateable && !f.IsCreateable() {
				goto skip
			}
			if c == FieldCritSearchable && !f.IsSearchable() {
				goto skip
			}
		}
		out = append(out, f)
	skip:
	}

	return out
}

func (v crudItem) HasLastModified() bool {
	for _, f := range v.fields {
		if f.Def.Ident() == "lastModified" {
			return true
		}
	}
	return false
}

func (f crudItem) HasCriteria(crit string) bool {
	return slices.Contains(f.opts.Criteria, crit)
}

// SkipCriteria opts an entry out of auto-generated Criteria via criteria: ["none"]
// in models.json - for entries whose filtering needs backend-specific logic (e.g. a
// field stored as a string in Mongo but exposed as an int in the API) that a
// generic per-field Criteria struct can't express, so a hand-written one is used
// instead and must not collide with the generated name.
func (f crudItem) SkipCriteria() bool {
	return slices.Contains(f.opts.Criteria, "none")
}

type crudField struct {
	Parent crudItem
	Def    meta.Leafable
	nested bool // inside a container rather than directly in the list
}

// describeRegex handles regexs that do not render will in Go's tag descriptions
// and therefore do not make it to docs/AI meta. Make an attempt to take
// the common patterns, but
func describeRegex(s string) (string, bool) {
	switch s {
	case `[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}`:
		return "any email address", true
	case `((\+[0-9]{3})|0)?[0-9]{3}[-]?[0-9]{4}`:
		return "any full or partial phone number like +0441234567, 123-4567 or 1234567", true
	case `(((\+[0-9]{3})|0)?[0-9]{3}[-]?[0-9]{4})|([0-9]{10})`:
		return "a 10-digit phone number like 5551234567, or a full or partial phone number like +0441234567, 123-4567 or 1234567", true
	case `(\(?\d{1,4}\)?[\s.-]?)?\d{1,4}[\s.-]?\d{1,4}[\s.-]?\d{1,7}`:
		return "a full phone number with some formatting flexiblity like '1 (417) 232-2314' or '2342341342'", true
	case `[^']*`:
		return "no single quotes", true
	}
	if strings.ContainsAny(s, `\"'`) {
		slog.Error("cannot place regex in docs so consider updating ncservice/codegen/cruder.go:describeRegex to swap it with human equivalent", "regex", s)
		return "", false
	}
	return s, true
}

func (f crudField) Description() string {
	desc := f.Def.(meta.Describable).Description()
	var patterns []string
	for _, p := range f.Def.Type().Patterns() {
		if s, describable := describeRegex(p.Pattern); describable {
			patterns = append(patterns, s)
		}
	}
	if len(patterns) > 0 {
		desc += ". Supported regular expressions: " + strings.Join(patterns, ", ")
	}
	var lengths []string
	for _, r := range f.Def.Type().Length() {
		lengths = append(lengths, r.String())
	}
	if len(lengths) > 0 {
		desc += ". Allowed string length: " + strings.Join(lengths, ", ")
	}
	var ranges []string
	for _, r := range f.Def.Type().Range() {
		ranges = append(ranges, r.String())
	}
	if len(ranges) > 0 {
		desc += ". Allowed number ranges: " + strings.Join(ranges, ", ")
	}
	return desc
}

func (f crudField) IsKey() bool {
	if f.nested {
		// keys belong to the list itself, a nested leaf sharing a key's name is not one
		return false
	}
	for _, k := range f.Parent.Def.KeyMeta() {
		if k.Ident() == f.Def.Ident() {
			return true
		}
	}
	return false
}

func (f crudField) Deref() string {
	if f.IsNullable() {
		return "*"
	}
	return ""
}

func (f crudField) Ref() string {
	if f.IsNullable() {
		return "&"
	}
	return ""
}

func (f crudField) Name() string {
	return strcase.UpperCamelCase(f.Def.Ident())
}

func (f crudField) Col() string {
	var col string
	if f.Parent.Parent.Options.SnakeCase {
		col = ncservice.SnakeCase(f.Def.Ident())
	} else {
		col = strcase.UpperCamelCase(f.Def.Ident())
	}

	return getExtension(f.Def, "col", col)
}

func getExtension(def meta.HasExtensions, extName string, defaultValue string) string {
	x := meta.FindExtension(extName, def.Extensions())
	if x != nil {
		return x.Argument()
	}
	return defaultValue
}

func hasExtension(def meta.Definition, extName string) bool {
	return meta.FindExtension(extName, def.Extensions()) != nil
}

func (f crudField) scopes() []string {
	return strings.Split(getExtension(f.Def, "scopes", "create,read,update"), ",")
}

func (f crudField) hasCustomScopes() bool {
	return hasExtension(f.Def, "scopes")
}

func (f crudField) IsUpdateable() bool {
	updateable := slices.Contains(f.scopes(), "update")
	return updateable &&
		(!f.IsKey() || f.hasCustomScopes()) // keys are not updateable unless explicitly marked createable, but even then it's safer to not allow updates
}

func (f crudField) IsCreateable() bool {
	createable := slices.Contains(f.scopes(), "create")
	return createable &&
		(!f.IsKey() || f.hasCustomScopes())
}

func (f crudField) IsReadable() bool {
	if !f.hasCustomScopes() && f.IsPassword() {
		return false
	}
	return slices.Contains(f.scopes(), "read")
}

func (f crudField) IsSearchable() bool {
	switch getExtension(f.Def, "searchopts", "") {
	case "no":
		return false
	}
	return f.IsReadable()
}

func (f crudField) IsNullable() bool {
	return hasExtension(f.Def, "nullable")
}

func (f crudField) GoType() string {
	t := f.GoRawType()
	if f.IsNullable() && !f.Def.Type().Format().IsList() {
		t = "*" + t
	}
	return t
}

func (f crudField) isEnum() bool {
	return f.Parent.Parent.Enums[f.GoRawType()].Name != ""
}

func (f crudField) getEnumValues() []EnumValue {
	return f.Parent.Parent.Enums[f.GoRawType()].Values()
}

func (f crudField) TableTag() string {
	tbl := getExtension(f.Def, "table", "")
	if tbl != "" {
		return fmt.Sprintf(` table:"%s"`, tbl)
	}
	return ""
}

// IsArray reports whether this field is a leaf-list packed into a single delimited
// database column (e.g. via the Csv2String/Csv2Int/Pipe2String serializers), as opposed
// to a leaf-list backed by a separate join table (x:table). Only the former needs
// member-wise matching (e.g. FIND_IN_SET) when searched.
func (f crudField) IsArray() bool {
	if _, ok := f.Def.(*meta.LeafList); !ok {
		return false
	}
	return getExtension(f.Def, "serializer", "") != ""
}

func (f crudField) ArrayTag() string {
	if f.IsArray() {
		return ` array:"true"`
	}
	return ""
}

func (f crudField) IsPassword() bool {
	return hasExtension(f.Def, "password")
}

// IsApiHidden reports whether the field should be excluded from JSON API output
// while still being readable everywhere else (bson, gorm, etc). Unlike password
// (which hides a field from every format via IsReadable), this only suppresses
// the JSON tag - for fields whose storage-layer decoding must stay intact (e.g. a
// Mongo document needs to keep decoding a field) even though it should never be
// exposed to API consumers directly.
func (f crudField) IsApiHidden() bool {
	return hasExtension(f.Def, "apiHidden")
}

func (f crudField) PasswordTag() string {
	if f.IsPassword() {
		return (` password:"true"`)
	}
	return ""
}

func (f crudField) getEnumType() string {
	e := Enum{
		Def: f.Def.Type(),
	}
	if f.Def.Type().Ident() == "enumeration" {
		e.Name = f.Name() + "Enum"
		e.Prefix = f.Name()
	} else {
		e.Name = strcase.UpperCamelCase(f.Def.Type().Ident())
		e.Prefix = e.Name
	}
	f.Parent.Parent.Enums[e.Name] = e
	return e.Name
}

func (f crudField) DefaultValue() *string {
	def := f.Def.DefaultValue()
	switch val := def.(type) {
	case string:
		if val == "" {
			return nil
		}
		if f.GoRawType() == "string" || f.GoRawType() == "time.Time" {
			return ncservice.Ptr(fmt.Sprintf("'%v'", val))
		}
		return ncservice.Ptr(val)
	case []string:
		// TODO: Impliment default value logic
		return nil
	default:
		log.Fatalf("unsupported type: %v", val)
	}
	return nil
}

func (f crudField) SearchType() string {
	ptrType := f.GoTypePtr()
	override := getExtension(f.Def, "searchopts", "")
	if override != "none" {
		if override == "id" {
			return "*database.IdField[" + f.GoRawType() + "]"
		}
		switch ptrType {
		case "*string", "[]string":
			return "*database.StringField"
		case "*int", "*int64", "*uint", "*uint64", "*float64":
			return "*database.NumberField[" + f.GoRawType() + "]"
		case "*time.Time":
			return "*database.DateField"
		}
	}
	return ptrType
}

func (f crudField) GoTypePtr() string {
	raw := f.GoRawType()
	if strings.HasPrefix(raw, "[]") || strings.HasPrefix(raw, "*") {
		// arrays are already like pointers, so we don't need to add another level of indirection
		return raw
	}
	return "*" + raw
}

func (f crudField) GoRawType() string {
	t := f.Def.Type().Resolve()
	goType := getExtension(t, "gotype", "")
	if goType != "" {
		return goType
	}
	if t.Format() == val.FmtEnum {
		goType = f.getEnumType()
	} else {
		typeIdent := t.Ident()
		switch typeIdent {
		case "int32":
			goType = "int"
		case "dateTime":
			goType = "time.Time"
		case "boolean":
			goType = "bool"
		case "string", "email":
			goType = "string"
		case "decimal64":
			goType = "float64"
		default:
			goType = t.Format().String()
		}
	}

	if _, ok := f.Def.(*meta.LeafList); ok {
		goType = "[]" + goType
	}
	return goType
}

func (f crudField) ForeignKeyTag() string {
	if path := f.Def.Type().Path(); path != "" {
		targetDef := meta.Find(f.Def, path).(meta.Leafable)
		targetField := f.Parent.Parent.resolveFieldPath(targetDef)
		return fmt.Sprintf(` fk:"%s.%s"`, targetField.Parent.Table(), targetField.Col())
	}
	return "" // not a foreign key
}

func (v crudItem) Table() string {
	return getExtension(v.Def, "table", strcase.UpperCamelCase(v.Def.Ident()))
}

func (v crudItem) HasCollection() bool {
	return hasExtension(v.Def, "collection")
}

func (v crudItem) Collection() string {
	return getExtension(v.Def, "collection", "")
}

func (v crudItem) Struct() string {
	return getExtension(v.Def, "struct", strcase.UpperCamelCase(v.Def.Ident()))
}

type Enum struct {
	Name   string
	Prefix string
	Def    *meta.Type
}

type EnumValue struct {
	Parent *Enum
	Def    *meta.Enum
}

func (ev EnumValue) Ident() string {
	return strcase.UpperCamelCase(ev.Def.Ident())
}

func (ev EnumValue) Value() string {
	return ev.Def.Ident()
}

func (ev EnumValue) DatabaseValue() string {
	if ev.Parent.GoType() == "string" {
		return fmt.Sprintf("%q", getExtension(ev.Def, "enumvalue", ev.Def.Ident()))
	}
	return fmt.Sprintf("%d", ev.Def.Value())
}

func (e Enum) Values() []EnumValue {
	var out []EnumValue
	for _, v := range e.Def.Enums() {
		out = append(out, EnumValue{
			Parent: &e,
			Def:    v,
		})
	}
	return out
}

func (e Enum) GoType() string {
	x := meta.FindExtension("enumAsInt", e.Def.Extensions())
	if x != nil {
		return "int"
	}
	return "string"
}
