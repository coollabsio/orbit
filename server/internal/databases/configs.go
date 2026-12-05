package databases

import (
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// The property configs of relations, rollups and unique IDs, with their stored JSON shapes. Their logic is
// in relations.go, rollups.go and unique_id.go.

type RelationLimit string

const (
	RelationNone RelationLimit = "none"
	RelationOne  RelationLimit = "one"
)

func (l *RelationLimit) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, l, []RelationLimit{RelationNone, RelationOne})
}

type RelationConfig struct {
	// The target database.
	DatabaseID id.ID         `json:"database_id"`
	Limit      RelationLimit `json:"limit" default:""`
	// The other property of a two-way pair, in the target database.
	SyncedPropertyID *id.ID `json:"synced_property_id"`
	// The links of the pair are stored under this property (a one-way relation is primary).
	Primary bool `json:"primary" default:""`
	// Input only: "Show on <target database>". Absent keeps the pairing as it is. Never written.
	TwoWay *bool `json:"-"`
}

func (c *RelationConfig) UnmarshalJSON(data []byte) error {
	var in struct {
		DatabaseID       id.ID         `json:"database_id"`
		Limit            RelationLimit `json:"limit" default:""`
		SyncedPropertyID *id.ID        `json:"synced_property_id"`
		Primary          bool          `json:"primary" default:""`
		TwoWay           *bool         `json:"two_way"`
	}
	in.Limit, in.Primary = RelationNone, true
	if err := httpx.DecodeStrict(data, &in); err != nil {
		return err
	}
	*c = RelationConfig{DatabaseID: in.DatabaseID, Limit: in.Limit, SyncedPropertyID: in.SyncedPropertyID,
		Primary: in.Primary, TwoWay: in.TwoWay}
	return nil
}

type RollupFunction string

var rollupFunctions = []RollupFunction{"show_original", "show_unique", "count_all", "count_values",
	"count_unique", "count_empty", "count_not_empty", "percent_empty", "percent_not_empty", "sum", "average",
	"median", "min", "max", "range", "earliest_date", "latest_date", "date_range", "checked", "unchecked",
	"percent_checked", "percent_unchecked"}

func (f *RollupFunction) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, f, rollupFunctions)
}

type RollupConfig struct {
	// A relation property of the same database.
	RelationPropertyID id.ID `json:"relation_property_id"`
	// A property of the relation's target database.
	TargetPropertyID id.ID          `json:"target_property_id"`
	Function         RollupFunction `json:"function"`
}

func (c *RollupConfig) UnmarshalJSON(data []byte) error {
	type plain RollupConfig
	var value plain
	if err := httpx.DecodeStrict(data, &value); err != nil {
		return err
	}
	*c = RollupConfig(value)
	return nil
}

type UniqueIdConfig struct {
	// Shown before the number, as PREFIX-12.
	Prefix *string `json:"prefix"`
	// The number of the next row. Only the server changes it.
	Next int64 `json:"next" default:""`
}

func defaultUniqueIdConfig() UniqueIdConfig { return UniqueIdConfig{Next: 1} }

func (c *UniqueIdConfig) UnmarshalJSON(data []byte) error {
	type plain UniqueIdConfig
	value := plain(defaultUniqueIdConfig())
	if err := httpx.DecodeStrict(data, &value); err != nil {
		return err
	}
	*c = UniqueIdConfig(value)
	return nil
}
