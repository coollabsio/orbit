package databases

// Backup items: the backup item code fills DatabaseData from a snapshot.

import "github.com/coollabsio/orbit/server/internal/platform/id"

// AddProperty adds a property of the database databaseID (original ids).
func (d *DatabaseData) AddProperty(databaseID id.ID, property Property) {
	d.properties = append(d.properties, databaseProperty{DatabaseID: databaseID, Property: property})
}

// AddView adds a view of the database databaseID (original ids).
func (d *DatabaseData) AddView(databaseID id.ID, view DatabaseView) {
	d.views = append(d.views, databaseView{DatabaseID: databaseID, View: view})
}

// AddTemplate adds a template of a copied database.
func (d *DatabaseData) AddTemplate(template TemplateCopy) {
	d.templates = append(d.templates, template)
}
