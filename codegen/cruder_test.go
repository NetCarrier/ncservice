package codegen

import (
	"bytes"
	"go/format"
	"strings"
	"testing"
	"text/template"

	"github.com/freeconf/yang/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCrudItem(t *testing.T) {
	mstr := `module x {
		typedef t {
			type string;
		}
		typedef email {
		     type string;
		}
		list x {
			leaf y {
				type t;
			}
			leaf-list z {
				type int32;
			}
			leaf og {
			   description "Original Gangster";
			   type string {
			      pattern "[A-Z+]";
				  length "3..5";
			   }
			}
			leaf n {
			  description "Number";
			  type int32 {
				  range "10..500";
			  }
			}
			leaf-list f {
			    type email;
			}
		}
	}
	`
	m, err := parser.LoadModuleFromString(nil, mstr)
	require.NoError(t, err)
	opts := CrudOptions{
		Entries: []CrudOptionsEntry{
			{
				Table: "x",
				Ydef:  "x",
			},
		},
	}
	c := NewCruder(opts)
	require.NoError(t, c.read(m))
	x := c.Entries[0].fields[0]
	assert.Equal(t, "string", x.GoType())
	assert.Equal(t, "required", x.BindingTags("create"))
	z := c.Entries[0].fields[1]
	assert.Equal(t, "[]int", z.GoType())
	assert.Equal(t, "omitempty", z.BindingTags("create"))
	og := c.Entries[0].fields[2]
	assert.Equal(t, "Original Gangster. Supported regular expressions: [A-Z+]. Allowed string length: 3..5", og.Description())
	n := c.Entries[0].fields[3]
	assert.Equal(t, "Number. Allowed number ranges: 10..500", n.Description())
	f := c.Entries[0].fields[4]
	assert.Equal(t, "[]string", f.GoType())
}

func TestDescribeRegex(t *testing.T) {
	s, ok := describeRegex(`(((\+[0-9]{3})|0)?[0-9]{3}[-]?[0-9]{4})|([0-9]{10})`)
	assert.True(t, ok, "phone number pattern combining the 10-digit and partial/country-code forms should have a human description")
	assert.NotEmpty(t, s)

	_, ok = describeRegex(`^unmapped\d+pattern$`)
	assert.False(t, ok, "an unmapped pattern containing a backslash should fall back to not-describable")
}

func TestBsonTagsAndCollection(t *testing.T) {
	mstr := `module x {
		prefix "x";

		extension collection {
			argument "name";
		}

		extension scopes {
			argument "value";
		}

		extension col {
			argument "name";
		}

		list x {
			leaf y {
				type string;
			}
			leaf-list z {
				type int32;
			}
			leaf hidden {
				type string;
				x:scopes "create,update";
			}
			leaf renamed {
				type string;
				x:col "legacy_name";
			}
		}
		list withCollection {
			x:collection "mycoll";
			leaf id {
				type string;
			}
		}
	}
	`
	m, err := parser.LoadModuleFromString(nil, mstr)
	require.NoError(t, err)
	opts := CrudOptions{
		Entries: []CrudOptionsEntry{
			{Table: "x", Ydef: "x"},
			{Table: "withCollection", Ydef: "withCollection"},
		},
	}
	c := NewCruder(opts)
	require.NoError(t, c.read(m))

	y := c.Entries[0].fields[0]
	assert.Equal(t, y.JsonTags("read"), y.BsonTags("read"))
	assert.Equal(t, "y", y.BsonTags("read"))

	z := c.Entries[0].fields[1]
	assert.Equal(t, "z,omitempty", z.BsonTags("create"))

	hidden := c.Entries[0].fields[2]
	assert.Equal(t, "-", hidden.BsonTags("read"))

	renamed := c.Entries[0].fields[3]
	assert.Equal(t, "legacy_name", renamed.BsonTags("read"), "x:col override should apply to the bson tag too, not just gorm's")
	assert.Equal(t, "renamed", renamed.JsonTags("read"), "the json tag should be unaffected by x:col")

	assert.False(t, c.Entries[0].HasCollection())
	assert.Equal(t, "", c.Entries[0].Collection())

	assert.True(t, c.Entries[1].HasCollection())
	assert.Equal(t, "mycoll", c.Entries[1].Collection())
}

// TestEmbedTagsSkipCriteriaAndApiHidden covers the three helpers added for the
// fax-style embed pattern: a Mongo-backed entry with a skipped Criteria struct
// and a JSON-hidden field, alongside a plain table-backed entry for contrast.
func TestEmbedTagsSkipCriteriaAndApiHidden(t *testing.T) {
	mstr := `module x {
		prefix "x";

		extension collection {
			argument "name";
		}
		extension scopes {
			argument "value";
		}
		extension apiHidden {
			description "excluded from JSON but not from bson/gorm";
		}

		list withCollection {
			x:collection "mycoll";
			leaf id {
				type string;
			}
			leaf hidden {
				type string;
				x:scopes "create,read,update";
				x:apiHidden;
			}
		}
		list withoutCollection {
			leaf id {
				type string;
			}
		}
	}
	`
	m, err := parser.LoadModuleFromString(nil, mstr)
	require.NoError(t, err)
	opts := CrudOptions{
		Entries: []CrudOptionsEntry{
			{Table: "withCollection", Ydef: "withCollection", EmbedStruct: "computedFields", Criteria: []string{"none"}},
			{Table: "withoutCollection", Ydef: "withoutCollection"},
		},
	}
	c := NewCruder(opts)
	require.NoError(t, c.read(m))

	assert.Equal(t, `bson:",inline"`, c.Entries[0].EmbedTags(), "Mongo-backed models need bson inline to flatten the embed")
	assert.Equal(t, "", c.Entries[1].EmbedTags(), "GORM already flattens anonymous embeds without a tag")

	assert.True(t, c.Entries[0].SkipCriteria(), `criteria: ["none"] opts out of the generated Criteria struct`)
	assert.False(t, c.Entries[1].SkipCriteria(), "no criteria configured at all should not skip")

	hidden := c.Entries[0].fields[1]
	assert.True(t, hidden.IsApiHidden())
	assert.Equal(t, "-", hidden.JsonTags("read"), "apiHidden must suppress the read JSON tag")
	assert.Equal(t, "-", hidden.JsonTags("create"), "apiHidden suppresses JSON in every scope, not just read, even though this field is otherwise createable")
}

func TestClearFlags(t *testing.T) {
	mstr := `module x {
		prefix "x";

		extension scopes {
			argument "value";
		}
		extension noClear {
			description "list is emptied some other way, so it gets no clear flag";
		}
		extension clearDescription {
			argument "description";
		}
		extension nullable;
		extension serializer {
			argument "name";
		}

		list account {
			key id;
			leaf id {
				type int32;
			}
			leaf name {
				type string;
			}
			leaf nick {
				description "Short name.";
				type string;
				x:nullable;
			}
			leaf maxCalls {
				description "Most calls at once; NULL inherits the tenant's.";
				type int32;
				x:nullable;
				x:clearDescription "Set true on update to inherit the tenant's limit again, leaving maxCalls out.";
			}
			leaf ring {
				type int32;
				x:nullable;
				default 60;
			}
			leaf required {
				type string;
				x:nullable;
				mandatory true;
			}
			leaf pinned {
				type string;
				x:nullable;
				x:noClear;
			}
			leaf createOnlyNullable {
				type string;
				x:nullable;
				x:scopes "create,read";
			}
			leaf-list authorizedOriginatingIPs {
				description "List of source IP addresses.";
				type string;
				x:serializer "Csv2String";
				x:clearDescription "Set true on update to remove every authorized IP, leaving authorizedOriginatingIPs out.";
			}
			leaf-list codecs {
				description "Forced codecs";
				type string;
			}
			leaf-list topics {
				type string;
				min-elements 1;
			}
			leaf-list supervisorIds {
				type int32;
				x:noClear;
			}
			leaf-list createOnly {
				type string;
				x:scopes "create,read";
			}
		}
	}
	`
	m, err := parser.LoadModuleFromString(nil, mstr)
	require.NoError(t, err)
	c := NewCruder(CrudOptions{Entries: []CrudOptionsEntry{{Table: "account", Ydef: "account"}}})
	require.NoError(t, c.read(m))
	fields := make(map[string]crudField)
	for _, f := range c.Entries[0].fields {
		fields[f.Def.Ident()] = f
	}

	for ident, want := range map[string]bool{
		"id":                       false, // key, and not a list
		"name":                     false, // not nullable
		"nick":                     true,
		"maxCalls":                 true,
		"ring":                     true,  // reset to its default
		"required":                 false, // mandatory
		"pinned":                   false, // x:noClear
		"createOnlyNullable":       false, // not updateable
		"authorizedOriginatingIPs": true,
		"codecs":                   true,
		"topics":                   false, // min-elements: must keep entries
		"supervisorIds":            false, // x:noClear
		"createOnly":               false, // not updateable
	} {
		assert.Equal(t, want, fields[ident].IsClearable(), ident)
	}

	ips := fields["authorizedOriginatingIPs"]
	assert.Equal(t, "ClearAuthorizedOriginatingIPs", ips.ClearName())
	assert.Equal(t, "clearAuthorizedOriginatingIPs", ips.ClearJsonName())
	assert.Equal(t, `clears:"AuthorizedOriginatingIPs"`, ips.ClearTag())
	assert.Equal(t, "Set true on update to remove every authorized IP, leaving authorizedOriginatingIPs out.", ips.ClearDescription(), "x:clearDescription")
	assert.Equal(t, ` jsonschema:"List of source IP addresses. On update, leave it out to keep the current list; to remove every entry, send clearAuthorizedOriginatingIPs true instead ([] is refused)."`, ips.JsonSchemaTagFor("update"))
	assert.Equal(t, ` jsonschema:"List of source IP addresses."`, ips.JsonSchemaTagFor("create"), "only update says how to empty the list")
	assert.Equal(t, ips.JsonSchemaTagFor("create"), ips.JsonSchemaTag())

	codecs := fields["codecs"]
	assert.Equal(t, "Set true on update to remove every entry from codecs, leaving codecs out.", codecs.ClearDescription(), "general description")
	assert.Equal(t, ` jsonschema:"Forced codecs. On update, leave it out to keep the current list; to remove every entry, send clearCodecs true instead ([] is refused)."`, codecs.JsonSchemaTagFor("update"))

	// a nullable leaf on a NOT NULL column gets no flag; a table the database doesn't have
	// (e.g. a Mongo collection) says nothing
	c.notNullCols = map[string]bool{"account.Nick": true, "other.MaxCalls": true}
	assert.False(t, fields["nick"].IsClearable(), "NOT NULL column")
	assert.True(t, fields["maxCalls"].IsClearable(), "NOT NULL only in another table")
	c.notNullCols = nil

	nick := fields["nick"]
	assert.Equal(t, "ClearNick", nick.ClearName())
	assert.Equal(t, "Set true on update to clear nick, leaving nick out.", nick.ClearDescription(), "general description")
	assert.Equal(t, ` jsonschema:"Short name. On update, leave it out to keep the current value; to clear it, send clearNick true instead."`, nick.JsonSchemaTagFor("update"))
	assert.Equal(t, ` jsonschema:"Short name."`, nick.JsonSchemaTagFor("create"))
	assert.Equal(t, "Set true on update to inherit the tenant's limit again, leaving maxCalls out.", fields["maxCalls"].ClearDescription(), "x:clearDescription")

	ring := fields["ring"]
	assert.Equal(t, "Set true on update to reset ring to its default, leaving ring out.", ring.ClearDescription())
	assert.Equal(t, ` jsonschema:"On update, leave it out to keep the current value; to reset it to its default, send clearRing true."`, ring.JsonSchemaTagFor("update"))

	topics := fields["topics"]
	assert.Equal(t, "", topics.JsonSchemaTagFor("update"), "no clear flag, nothing to add")

	tmpl := template.Must(template.New("t").Parse(`package x
{{- range .Entries }}
type {{ .Struct }}Update struct {
{{- range .Fields "updateable" }}
	{{ .Name }} {{ .GoTypePtr }} ` + "`" + `json:"{{ .JsonTags "update" }}" gorm:"{{ .GormTags }}"{{ .JsonSchemaTagFor "update" }}` + "`" + `
{{- if .IsClearable }}
	{{ .ClearName }} *bool ` + "`" + `json:"{{ .ClearJsonName }},omitempty" gorm:"-" {{ .ClearTag }} binding:"omitempty"{{ .ClearJsonSchemaTag }}` + "`" + `
{{- end }}
{{- end }}
}
{{- end }}
`))
	var out bytes.Buffer
	require.NoError(t, tmpl.Execute(&out, c))
	src, err := format.Source(out.Bytes())
	require.NoError(t, err, "generated code should be valid Go:\n%s", out.String())
	gen := strings.Join(strings.Fields(string(src)), " ")
	for _, want := range []string{
		"ClearAuthorizedOriginatingIPs *bool `json:\"clearAuthorizedOriginatingIPs,omitempty\" gorm:\"-\" clears:\"AuthorizedOriginatingIPs\" binding:\"omitempty\" jsonschema:\"Set true on update to remove every authorized IP, leaving authorizedOriginatingIPs out.\"`",
		"ClearCodecs *bool `json:\"clearCodecs,omitempty\" gorm:\"-\" clears:\"Codecs\"",
		"ClearNick *bool `json:\"clearNick,omitempty\" gorm:\"-\" clears:\"Nick\"",
		"ClearMaxCalls *bool `json:\"clearMaxCalls,omitempty\" gorm:\"-\" clears:\"MaxCalls\"",
	} {
		assert.True(t, strings.Contains(gen, want), "missing %q in:\n%s", want, gen)
	}
	for _, unwanted := range []string{"ClearTopics", "ClearSupervisorIds", "ClearCreateOnly", "ClearName ", "ClearId", "ClearRequired", "ClearPinned"} {
		assert.False(t, strings.Contains(gen, unwanted), "unexpected %q in:\n%s", unwanted, gen)
	}
}
