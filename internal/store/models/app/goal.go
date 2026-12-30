package app

import "time"

type GoalMeasurement struct {
	ID             int    `gorm:"primaryKey;autoIncrement"`
	Object         string `gorm:"not null;uniqueIndex:idx_goal_measurement_object_filter"`
	Filter         string `gorm:"not null;uniqueIndex:idx_goal_measurement_object_filter"`
	TargetGUID     string `gorm:"index"`
	MethodRevision int
	// StackID and MasterRevision identify the published master this result
	// used. Old measurements with no revision are remeasured.
	StackID        int
	MasterRevision string
	// WasMeasured retains successful readiness history through a later
	// insufficient result, without treating the old metrics as current.
	WasMeasured    bool `gorm:"default:false"`
	Subs           int
	Levels         int
	EffectiveHours float64
	Sky            float64
	Signal         float64
	NoiseA         float64
	NoiseB         float64
	NoiseNow       float64
	SNR            float64
	Depth          *float64
	ZeroPoint      *float64
	GainPerHourPct float64
	HeldOutErrPct  *float64
	LowConfidence  bool
	RegionHash     string
	BandFraction   float64
	Points         string  `gorm:"type:text"`
	Error          *string `gorm:"type:text"`
	MeasuredAt     time.Time
	SubsTotal      int
	NebFraction    float64
	NoiseMask      string
	LowReason      string
	PixelScale     float64
	ZeroPointStars int
	Seconds        float64
	DepthSystem    string
	DepthBand      string
	DepthApprox    bool `gorm:"default:false"`
	SkyRev         int  `gorm:"default:0"`
}

type GoalMask struct {
	ID             int    `gorm:"primaryKey;autoIncrement"`
	Object         string `gorm:"not null;uniqueIndex:idx_goal_mask_object_filter"`
	Filter         string `gorm:"not null;uniqueIndex:idx_goal_mask_object_filter"`
	StackID        int
	MasterRevision string
	Width          int
	Height         int
	Bin            int
	FrameWidth     int
	FrameHeight    int
	Source         string
	NoiseMask      string
	Sky            float64
	BandLo         *float64
	BandHi         *float64
	Covered        int
	Band           int
	Stars          int
	SkyPixels      int
	Subs           int
	Data           []byte
	MeasuredAt     time.Time
}

type XPField struct {
	ID        int    `gorm:"primaryKey;autoIncrement"`
	Object    string `gorm:"not null;uniqueIndex"`
	RA        float64
	Dec       float64
	Radius    float64
	Stars     string `gorm:"type:text"`
	FetchedAt time.Time
}

type SkySample struct {
	ID         int        `gorm:"primaryKey;autoIncrement"`
	FrameID    int        `gorm:"not null;uniqueIndex"`
	Object     string     `gorm:"index"`
	Filter     string     `gorm:"index"`
	Night      *time.Time `gorm:"type:date;index"`
	DateObs    *time.Time
	SkyRate    float64
	ZeroPoint  float64
	PixelScale float64
	SkyMag     float64
	MeasuredAt time.Time
}

type GaiaField struct {
	ID        int    `gorm:"primaryKey;autoIncrement"`
	Object    string `gorm:"not null;uniqueIndex"`
	RA        float64
	Dec       float64
	Radius    float64
	Stars     string `gorm:"type:text"`
	FetchedAt time.Time
}

type HAlphaMap struct {
	ID        int    `gorm:"primaryKey;autoIncrement"`
	Source    string `gorm:"not null;index"`
	Width     int
	Height    int
	CRPix1    float64
	CRPix2    float64
	CDelt1    float64
	CDelt2    float64
	CRVal1    float64
	CRVal2    float64
	Data      []byte
	FetchedAt time.Time
}

type SkyCutout struct {
	ID          int    `gorm:"primaryKey;autoIncrement"`
	Key         string `gorm:"not null;uniqueIndex"`
	ContentType string
	ETag        string
	Data        []byte
	FetchedAt   time.Time `gorm:"index"`
	UsedAt      time.Time
}
