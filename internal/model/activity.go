// SPDX-License-Identifier: AGPL-3.0-only

package model

import (
	"slices"
	"strings"
)

// activities are the activity types, in alphabetical order. A workout carries one of them whatever the
// provider calls it.
var activities = []string{
	"american_football",
	"archery",
	"australian_football",
	"badminton",
	"barre",
	"baseball",
	"basketball",
	"bowling",
	"boxing",
	"climbing",
	"cooldown",
	"core_training",
	"cricket",
	"cross_country_skiing",
	"cross_training",
	"curling",
	"cycling",
	"dance",
	"disc_sports",
	"downhill_skiing",
	"elliptical",
	"equestrian_sports",
	"fencing",
	"fishing",
	"fitness_gaming",
	"flexibility",
	"functional_strength_training",
	"golf",
	"gymnastics",
	"hand_cycling",
	"handball",
	"high_intensity_interval_training",
	"hiking",
	"hockey",
	"hunting",
	"jump_rope",
	"kickboxing",
	"lacrosse",
	"martial_arts",
	"mind_and_body",
	"mixed_cardio",
	"other",
	"paddle_sports",
	"pickleball",
	"pilates",
	"play",
	"preparation_and_recovery",
	"racquetball",
	"rowing",
	"rugby",
	"running",
	"sailing",
	"skating_sports",
	"snow_sports",
	"snowboarding",
	"soccer",
	"social_dance",
	"softball",
	"squash",
	"stair_climbing",
	"step_training",
	"surfing_sports",
	"swim_bike_run",
	"swimming",
	"swimming_open_water",
	"table_tennis",
	"tai_chi",
	"tennis",
	"track_and_field",
	"traditional_strength_training",
	"transition",
	"underwater_diving",
	"volleyball",
	"walking",
	"water_fitness",
	"water_polo",
	"water_sports",
	"wheelchair_run_pace",
	"wheelchair_walk_pace",
	"wrestling",
	"yoga",
}

// activityAliases maps a name some source gives a sport to the listed name of that sport.
var activityAliases = map[string]string{
	"stairs":                          "stair_climbing",
	"stair_climbing_machine":          "stair_climbing",
	"mixed_metabolic_cardio_training": "mixed_cardio",
	"exercise_class":                  "mixed_cardio",
	"boot_camp":                       "mixed_cardio",
	"rowing_machine":                  "rowing",
	"biking":                          "cycling",
	"biking_stationary":               "cycling",
	"running_treadmill":               "running",
	"swimming_pool":                   "swimming",
	"open_water_swimming":             "swimming_open_water",
	"dancing":                         "dance",
	"strength_training":               "traditional_strength_training",
	"weightlifting":                   "traditional_strength_training",
	"rock_climbing":                   "climbing",
	"ice_hockey":                      "hockey",
	"roller_hockey":                   "hockey",
	"ice_skating":                     "skating_sports",
	"skating":                         "skating_sports",
	"skiing":                          "downhill_skiing",
	"football_american":               "american_football",
	"football_australian":             "australian_football",
	"frisbee_disc":                    "disc_sports",
	"paddling":                        "paddle_sports",
	"scuba_diving":                    "underwater_diving",
	"stretching":                      "flexibility",
	"calisthenics":                    "functional_strength_training",
	"surfing":                         "surfing_sports",
	"wheelchair":                      "wheelchair_walk_pace",
	"other_workout":                   "other",
	"":                                "other",
}

// aliasesOf is activityAliases the other way round: the sorted aliases of each listed name.
var aliasesOf = func() map[string][]string {
	out := map[string][]string{}
	for alias, name := range activityAliases {
		out[name] = append(out[name], alias)
	}
	for _, list := range out {
		slices.Sort(list)
	}
	return out
}()

// Activities is the list of activity types, in alphabetical order.
func Activities() []string { return slices.Clone(activities) }

// CanonicalActivity is the listed name of name for a record of provider ("" when it does not matter). A
// name that is neither listed nor an alias comes back lowercased and trimmed: nothing is thrown away.
func CanonicalActivity(provider, name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	// HealthKit's activity 83 is the time between two sports. It was stored as open water swimming.
	if provider == "apple_health" && n == "swimming_open_water" {
		return "transition"
	}
	if listed, ok := activityAliases[n]; ok {
		return listed
	}
	return n
}

// ActivityAliases are the stored names a filter on name has to look for, name first.
func ActivityAliases(name string) []string {
	n := CanonicalActivity("", name)
	return append([]string{n}, aliasesOf[n]...)
}

// StandHourLabel is the label of an apple_stand_hour value: 0 is stood, 1 is idle, anything else has none.
func StandHourLabel(value int) string {
	switch value {
	case 0:
		return "stood"
	case 1:
		return "idle"
	}
	return ""
}
