package payload

// Planet matches structs.structs.EventPlanet.planet.
// SQL handler: cache.handle_event_planet
// (cache-trigger-add-queue-20260427-ugc-fields.sql:312-419)
//
// space/air/land/water mirror Fleet — raw jsonb, handler reassembles map.
// Name is chain UGC; handler only writes structs.planet.name when non-empty.
type Planet struct {
	ID                string  `json:"id"`
	Sector            JSONInt `json:"sector"`
	MaxOre            JSONInt `json:"maxOre"`
	Creator           string  `json:"creator"`
	Owner             string  `json:"owner"`
	Space             Raw     `json:"space"`
	Air               Raw     `json:"air"`
	Land              Raw     `json:"land"`
	Water             Raw     `json:"water"`
	SpaceSlots        JSONInt `json:"spaceSlots"`
	AirSlots          JSONInt `json:"airSlots"`
	LandSlots         JSONInt `json:"landSlots"`
	WaterSlots        JSONInt `json:"waterSlots"`
	Status            string  `json:"status"`
	LocationListStart string  `json:"locationListStart"`
	LocationListEnd   string  `json:"locationListEnd"`
	LocationListLast  *string `json:"locationListLast"`
	LocationListCount *Uint64 `json:"locationListCount"`
	LocationListExtra *Uint64 `json:"locationListExtra"`
	RaidOpening       Raw     `json:"raidOpening"`
	Name              string  `json:"name"`
}
