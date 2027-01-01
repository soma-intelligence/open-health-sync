// SPDX-License-Identifier: AGPL-3.0-only

package model

import (
	"slices"
	"strings"
)

// Which records come from a device worn on the body: the merged view ranks them before the others of the same
// source (a watch before a phone). This is the only definition, in Go for opened rows and in SQL for clear ones.

// WornSlugs are the sources whose devices are worn on the body, unless the record names another device.
var WornSlugs = []string{"garmin", "oura", "polar", "ultrahuman", "whoop"}

// WornDeviceTypes are the device types a source sends for something worn.
var WornDeviceTypes = []string{"chest_strap", "fitness_band", "ring", "watch"}

// otherDeviceTypes are the types of a device that is not worn, or not on the body all day. A text that is in
// neither list says nothing: it can be a model.
var otherDeviceTypes = []string{"head_mounted", "phone", "scale", "smart_display"}

// deviceTypeProvider is the provider whose records say their device type in metadata.
const deviceTypeProvider = "health_connect"

// Worn reports whether a record comes from a device worn on the body. deviceType is what the source sends
// (a text that names no known type, as "" and "unknown", says nothing); names are the product, the model and the
// source's name.
func Worn(slug, deviceType string, names ...string) bool {
	switch t := strings.ToLower(deviceType); {
	case slices.Contains(WornDeviceTypes, t):
		return true
	case slices.Contains(otherDeviceTypes, t):
		return false
	}
	return slices.Contains(WornSlugs, slug) || slices.ContainsFunc(names, func(n string) bool {
		return strings.Contains(strings.ToLower(n), "watch")
	})
}

// WornSQL is Worn as an SQL condition over expressions, for a row stored clear.
func WornSQL(slug, deviceType string, names ...string) string {
	t := "lower(" + deviceType + ")"
	return "(CASE WHEN " + t + " IN (" + sqlTexts(WornDeviceTypes) + ") THEN true WHEN " + t + " IN (" + sqlTexts(otherDeviceTypes) + ") THEN false ELSE " +
		slug + " IN (" + sqlTexts(WornSlugs) + ") OR concat_ws(' ', " + strings.Join(names, ", ") + ") ILIKE '%watch%' END)"
}

// StoredWorn corrects the worn column of a sealed row, or of an hourly bucket, written before this rule:
// Health Connect sends the device type, which is sealed, so its column is trusted; any other provider's row
// is worn when its column or its slug says so.
func StoredWorn(provider, slug string, worn bool) bool {
	return worn || (provider != deviceTypeProvider && slices.Contains(WornSlugs, slug))
}

// StoredWornSQL is StoredWorn as an SQL condition.
func StoredWornSQL(provider, slug, worn string) string {
	return "(" + worn + " OR (" + provider + " <> '" + deviceTypeProvider + "' AND " + slug + " IN (" + sqlTexts(WornSlugs) + ")))"
}

// sqlTexts are plain identifiers as a list of SQL text literals.
func sqlTexts(list []string) string { return "'" + strings.Join(list, "', '") + "'" }
