package ncservice

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type clearTestUpdate struct {
	Id        int            `json:"id" gorm:"column:id;primaryKey"`
	Name      *string        `json:"name,omitempty" gorm:"column:name"`
	IPs       []string       `json:"ips,omitempty" gorm:"column:ips;serializer:Csv2String"`
	ClearIPs  *bool          `json:"clearIps,omitempty" gorm:"-" clears:"IPs"`
	Groups    []int          `json:"groups,omitempty" gorm:"column:ug_name;-"`
	ClearGrps *bool          `json:"clearGroups,omitempty" gorm:"-" clears:"Groups"`
	Topics    []string       `json:"topics,omitempty" gorm:"column:topics"` // no clear flag
	Nick      *string        `json:"nick,omitempty" gorm:"column:nick"`
	ClearNick *bool          `json:"clearNick,omitempty" gorm:"-" clears:"Nick"`
	Limit     *int           `json:"limit,omitempty" gorm:"column:limit"`
	ClearLim  *bool          `json:"clearLimit,omitempty" gorm:"-" clears:"Limit"`
	On        *bool          `json:"on,omitempty" gorm:"column:on"`
	ClearOn   *bool          `json:"clearOn,omitempty" gorm:"-" clears:"On"`
	Ring      *int           `json:"ring,omitempty" gorm:"column:ring;default:60"`
	ClearRing *bool          `json:"clearRing,omitempty" gorm:"-" clears:"Ring"`
	Mode      *clearTestMode `json:"mode,omitempty" gorm:"column:mode;default:'DEFAULT'"`
	ClearMode *bool          `json:"clearMode,omitempty" gorm:"-" clears:"Mode"`
}

// clearTestMode is an enum whose database value differs from its API value.
type clearTestMode string

func (m *clearTestMode) Scan(v any) error {
	switch string(v.([]byte)) {
	case "DEFAULT":
		*m = "default"
	case "ANCHOR":
		*m = "anchor"
	default:
		return errors.New("bad mode")
	}
	return nil
}

type clearTestEntity struct {
	Id     int            `gorm:"column:id;primaryKey"`
	Name   string         `gorm:"column:name"`
	IPs    []string       `gorm:"column:ips;serializer:Csv2String"`
	Groups []int          `gorm:"column:ug_name;-"`
	Topics []string       `gorm:"column:topics"`
	Nick   *string        `gorm:"column:nick"`
	Limit  *int           `gorm:"column:limit"`
	On     *bool          `gorm:"column:on"`
	Ring   *int           `gorm:"column:ring;default:60"`
	Mode   *clearTestMode `gorm:"column:mode"`
}

func newClearTestEntity() clearTestEntity {
	return clearTestEntity{
		Id:     7,
		Name:   "orig",
		IPs:    []string{"192.0.2.1"},
		Groups: []int{1, 2},
		Topics: []string{"a"},
		Nick:   Ptr("nick"),
		Limit:  Ptr(5),
		On:     Ptr(true),
		Ring:   Ptr(5),
		Mode:   Ptr(clearTestMode("anchor")),
	}
}

func TestUpdateValues(t *testing.T) {
	apply := func(t *testing.T, u *clearTestUpdate) (clearTestEntity, error) {
		t.Helper()
		e := newClearTestEntity()
		vals, err := UpdateValues(u)
		if err != nil {
			return e, err
		}
		require.NoError(t, SetValues(&e, vals))
		return e, nil
	}

	t.Run("left out keeps", func(t *testing.T) {
		e, err := apply(t, &clearTestUpdate{Id: 7, Name: Ptr("new")})
		require.NoError(t, err)
		assert.Equal(t, "new", e.Name)
		assert.Equal(t, []string{"192.0.2.1"}, e.IPs)
		assert.Equal(t, []int{1, 2}, e.Groups)
		assert.Equal(t, []string{"a"}, e.Topics)
	})

	t.Run("entries replace", func(t *testing.T) {
		e, err := apply(t, &clearTestUpdate{Id: 7, IPs: []string{"198.51.100.7"}, Groups: []int{3}})
		require.NoError(t, err)
		assert.Equal(t, []string{"198.51.100.7"}, e.IPs)
		assert.Equal(t, []int{3}, e.Groups)
	})

	t.Run("flag false is the same as left out", func(t *testing.T) {
		e, err := apply(t, &clearTestUpdate{Id: 7, ClearIPs: Ptr(false)})
		require.NoError(t, err)
		assert.Equal(t, []string{"192.0.2.1"}, e.IPs)
	})

	t.Run("flag empties", func(t *testing.T) {
		u := &clearTestUpdate{Id: 7, ClearIPs: Ptr(true), ClearGrps: Ptr(true)}
		e, err := apply(t, u)
		require.NoError(t, err)
		assert.NotNil(t, e.IPs)
		assert.Empty(t, e.IPs)
		assert.NotNil(t, e.Groups)
		assert.Empty(t, e.Groups)
		assert.Equal(t, "orig", e.Name, "other fields left out stay")
		assert.Equal(t, []string{"a"}, e.Topics)
		// the request itself shows the list was emptied, for code that checks it
		assert.NotNil(t, u.IPs)
		assert.Empty(t, u.IPs)
		assert.NotNil(t, u.Groups)
		assert.Empty(t, u.Groups)
	})

	t.Run("empty list without flag refused", func(t *testing.T) {
		_, err := apply(t, &clearTestUpdate{Id: 7, IPs: []string{}})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrUser))
		assert.Equal(t, "user error: ips can't be emptied with []; to remove every entry, send clearIps true", err.Error())
	})

	t.Run("flag with entries refused", func(t *testing.T) {
		_, err := apply(t, &clearTestUpdate{Id: 7, Groups: []int{3}, ClearGrps: Ptr(true)})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrUser))
		assert.Equal(t, "user error: send groups or clearGroups, not both", err.Error())
	})

	t.Run("flag sets nullable fields to NULL", func(t *testing.T) {
		e, err := apply(t, &clearTestUpdate{Id: 7, ClearNick: Ptr(true), ClearLim: Ptr(true), ClearOn: Ptr(true)})
		require.NoError(t, err)
		assert.Nil(t, e.Nick)
		assert.Nil(t, e.Limit)
		assert.Nil(t, e.On)
		assert.Equal(t, "orig", e.Name, "other fields left out stay")
		assert.Equal(t, []string{"192.0.2.1"}, e.IPs)
	})

	t.Run("flag resets a field with a default to it", func(t *testing.T) {
		u := &clearTestUpdate{Id: 7, ClearRing: Ptr(true), ClearMode: Ptr(true)}
		e, err := apply(t, u)
		require.NoError(t, err)
		assert.Equal(t, Ptr(60), e.Ring)
		assert.Equal(t, Ptr(clearTestMode("default")), e.Mode, "read through its Scan")
		assert.Equal(t, Ptr(60), u.Ring, "the request shows the default, as if sent")
	})

	t.Run("nullable left out or flag false keeps", func(t *testing.T) {
		e, err := apply(t, &clearTestUpdate{Id: 7, ClearNick: Ptr(false)})
		require.NoError(t, err)
		assert.Equal(t, Ptr("nick"), e.Nick)
		assert.Equal(t, Ptr(5), e.Limit)
		assert.Equal(t, Ptr(true), e.On)
	})

	t.Run("zero values still set, not clear", func(t *testing.T) {
		e, err := apply(t, &clearTestUpdate{Id: 7, Nick: Ptr(""), Limit: Ptr(0), On: Ptr(false)})
		require.NoError(t, err)
		assert.Equal(t, Ptr(""), e.Nick)
		assert.Equal(t, Ptr(0), e.Limit)
		assert.Equal(t, Ptr(false), e.On)
	})

	t.Run("nullable flag with a value refused", func(t *testing.T) {
		_, err := apply(t, &clearTestUpdate{Id: 7, Limit: Ptr(0), ClearLim: Ptr(true)})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrUser))
		assert.Equal(t, "user error: send limit or clearLimit, not both", err.Error())
	})

	t.Run("list without a flag reads like FilterNotNil", func(t *testing.T) {
		e, err := apply(t, &clearTestUpdate{Id: 7, Topics: []string{}})
		require.NoError(t, err)
		assert.Equal(t, []string{"a"}, e.Topics)
	})

	t.Run("same values as FilterNotNil when no flag is set", func(t *testing.T) {
		u := &clearTestUpdate{Id: 7, Name: Ptr("new"), IPs: []string{"198.51.100.7"}}
		want, err := Values(u, FilterNotNil)
		require.NoError(t, err)
		got, err := UpdateValues(u)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
}

func TestUpdateValuesMisuse(t *testing.T) {
	_, err := UpdateValues(clearTestUpdate{})
	assert.ErrorContains(t, err, "want a pointer to a struct")

	type badTarget struct {
		Name  *string `json:"name" gorm:"column:name"`
		Clear *bool   `json:"clearName" clears:"Name"`
	}
	_, err = UpdateValues(&badTarget{})
	require.NoError(t, err, "a nullable field can have a clear flag")

	type notNullable struct {
		Name  string `json:"name" gorm:"column:name"`
		Clear *bool  `json:"clearName" clears:"Name"`
	}
	_, err = UpdateValues(&notNullable{})
	assert.ErrorContains(t, err, `clears "Name", which isn't a list or nullable field`)

	type missingTarget struct {
		Clear *bool `json:"clearX" clears:"X"`
	}
	_, err = UpdateValues(&missingTarget{})
	assert.ErrorContains(t, err, `clears "X", which isn't a list or nullable field`)

	type badFlag struct {
		X     []string `json:"x" gorm:"column:x"`
		Clear *string  `json:"clearX" clears:"X"`
	}
	_, err = UpdateValues(&badFlag{Clear: Ptr("yes")})
	assert.ErrorContains(t, err, "must be a bool or *bool")

	type plainBool struct {
		X     []string `json:"x" gorm:"column:x"`
		Clear bool     `json:"clearX" clears:"X"`
	}
	vals, err := UpdateValues(&plainBool{Clear: true})
	require.NoError(t, err)
	require.Len(t, vals, 1)
	assert.Equal(t, []string{}, vals[0].Val)
}

func TestValuesRefusesClearFlags(t *testing.T) {
	_, err := Values(&clearTestUpdate{Id: 7, ClearNick: Ptr(true)}, FilterNotNil)
	assert.ErrorContains(t, err, "clearTestUpdate.ClearNick is set, but clear flags are applied only by UpdateValues")

	_, err = Values(&clearTestUpdate{Id: 7, ClearNick: Ptr(false), Name: Ptr("x")}, FilterNotNil)
	assert.NoError(t, err, "a flag that's false is fine")
}

func TestSetValuesClear(t *testing.T) {
	e := newClearTestEntity()
	require.NoError(t, SetValues(&e, []Value{{Col: "nick"}}))
	assert.Equal(t, Ptr("nick"), e.Nick, "a nil value without Clear is skipped")

	require.NoError(t, SetValues(&e, []Value{{Col: "nick", Clear: true}}))
	assert.Nil(t, e.Nick)

	err := SetValues(&e, []Value{{Col: "name", Clear: true}})
	assert.ErrorContains(t, err, "can't clear string column name, which isn't nullable")
}
