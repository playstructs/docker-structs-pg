package payload

// Protobuf uint64 fields are strings on the JSON wire. Keep them lossless,
// including in snapshots of expired jobs awaiting lazy settlement.
type WorkOpening struct {
	StartHeight Uint64
	Header      []byte
}

type WorkView struct {
	Category, ObjectID, PlanetID, Status                                           string
	ProofVersion, OpeningBits, RequiredBits                                        uint32
	Challenge                                                                      []byte
	Height, StartHeight, FirstLegalHeight, WorkRange, DisplayedShield, Work, Limit Uint64
}

type ProductionClock struct {
	Version uint32
	ChainID string
	Day     Uint64
	Rules   struct {
		Work                                  Uint64
		WindowSeconds, MineSteps, RefineSteps uint32
	}
}

type ProductionJob struct {
	Day, StartHeight, StartSeconds, Draw, Work Uint64
	StartNanos, Step, Version                  uint32
	Header, Challenge                          []byte
}

type ProductionSlot struct {
	StructID, PlanetID string
	Attempt, SolvedDay Uint64
	HasSolved          bool
	Progress           uint32
	Job                *ProductionJob
}

type ProductionSnapshot struct {
	Owner struct {
		PlayerID     string
		Mine, Refine *ProductionSlot
	}
	StructsLoad *Uint64
}

// ProductionResult reports the operation's post-state for one slot. The
// owner snapshot contains both slots and may coalesce several operations.
type ProductionResult struct {
	Action       string
	CreditedStep uint32
	Payout       bool
	Window       struct {
		ChainID     string
		Height, Day Uint64
	}
	Production struct {
		ProductionSlot
		PlayerID            string
		Kind, Required      uint32
		Online, SolvedToday bool
	}
}
