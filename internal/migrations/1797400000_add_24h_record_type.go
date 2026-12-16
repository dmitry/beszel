package migrations

import (
	"slices"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Adds the daily "24h" record type used for history longer than 30 days.
func init() {
	collections := []string{"system_stats", "container_stats", "network_monitor_stats", "pve_stats"}
	m.Register(func(app core.App) error {
		for _, name := range collections {
			collection, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			if field, ok := collection.Fields.GetByName("type").(*core.SelectField); ok && !slices.Contains(field.Values, "24h") {
				field.Values = append(field.Values, "24h")
			}
			if err := app.Save(collection); err != nil {
				return err
			}
		}
		return nil
	}, func(app core.App) error {
		for _, name := range collections {
			collection, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			if field, ok := collection.Fields.GetByName("type").(*core.SelectField); ok {
				field.Values = slices.DeleteFunc(field.Values, func(v string) bool { return v == "24h" })
			}
			if err := app.Save(collection); err != nil {
				return err
			}
		}
		return nil
	})
}
