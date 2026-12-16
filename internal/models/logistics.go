package models

// The Logistics desk's records (migration 0069). Vehicle, driver, carrier and
// route on a shipment are the plate / name the desk picked, as text — see the
// migration header for why they are not foreign keys.

// Shipment is a last-mile consignment booked on the Logistics desk.
type Shipment struct {
	ID            string   `json:"id"                       db:"id" dbcast:"uuid"`
	Reference     string   `json:"reference"                db:"reference"`
	Date          string   `json:"date"                     db:"date" dbcast:"date"`
	Kind          string   `json:"kind"                     db:"kind"`
	Customer      string   `json:"customer"                 db:"customer"`
	SalesOrder    string   `json:"salesOrder,omitempty"     db:"sales_order"`
	DeliveryNote  string   `json:"deliveryNote,omitempty"   db:"delivery_note"`
	FromLocation  string   `json:"fromLocation"             db:"from_location"`
	ToLocation    string   `json:"toLocation"               db:"to_location"`
	Vehicle       string   `json:"vehicle,omitempty"        db:"vehicle"`
	Driver        string   `json:"driver,omitempty"         db:"driver"`
	Carrier       string   `json:"carrier,omitempty"        db:"carrier"`
	Route         string   `json:"route,omitempty"          db:"route"`
	Packages      string   `json:"packages,omitempty"       db:"packages"`
	WeightKg      *float64 `json:"weightKg,omitempty"       db:"weight_kg"`
	DeclaredValue *float64 `json:"declaredValue,omitempty"  db:"declared_value"`
	FreightCharge *float64 `json:"freightCharge,omitempty"  db:"freight_charge"`
	TrackingCode  string   `json:"trackingCode,omitempty"   db:"tracking_code"`
	ETA           string   `json:"eta"                      db:"eta" dbcast:"date"`
	DeliveredDate string   `json:"deliveredDate"            db:"delivered_date" dbcast:"date"`
	Status        string   `json:"status"                   db:"status"`
	Notes         string   `json:"notes,omitempty"          db:"notes"`
	Attachments   string   `json:"attachments,omitempty"    db:"attachments"`
	CreatedAt     string   `json:"createdAt" db:"created_at" dbcast:"timestamptz" dbdefault:"true"`
	UpdatedAt     string   `json:"updatedAt" db:"updated_at" dbcast:"timestamptz" dbdefault:"true"`
}

func (s Shipment) GetID() string    { return s.ID }
func (s *Shipment) SetID(id string) { s.ID = id }

// NamedRoute is a route dispatch plans with: a name, its ends, distance and hours.
type NamedRoute struct {
	ID           string   `json:"id"                      db:"id" dbcast:"uuid"`
	Name         string   `json:"name"                    db:"name"`
	Code         string   `json:"code,omitempty"          db:"code"`
	Zone         string   `json:"zone,omitempty"          db:"zone"`
	FromLocation string   `json:"fromLocation"            db:"from_location"`
	ToLocation   string   `json:"toLocation"              db:"to_location"`
	DistanceKm   *float64 `json:"distanceKm,omitempty"    db:"distance_km"`
	EstHours     *float64 `json:"estHours,omitempty"      db:"est_hours"`
	Status       string   `json:"status"                  db:"status"`
	Notes        string   `json:"notes,omitempty"         db:"notes"`
	CreatedAt    string   `json:"createdAt" db:"created_at" dbcast:"timestamptz" dbdefault:"true"`
	UpdatedAt    string   `json:"updatedAt" db:"updated_at" dbcast:"timestamptz" dbdefault:"true"`
}

func (r NamedRoute) GetID() string    { return r.ID }
func (r *NamedRoute) SetID(id string) { r.ID = id }

// LaneRate is one lane on the freight rate card, good in either direction.
type LaneRate struct {
	ID               string  `json:"id"                 db:"id" dbcast:"uuid"`
	FromLocation     string  `json:"fromLocation"       db:"from_location"`
	ToLocation       string  `json:"toLocation"         db:"to_location"`
	BaseCharge       float64 `json:"baseCharge"         db:"base_charge"`
	PerTonne         float64 `json:"perTonne"           db:"per_tonne"`
	FuelSurchargePct float64 `json:"fuelSurchargePct"   db:"fuel_surcharge_pct"`
	BorderFee        float64 `json:"borderFee"          db:"border_fee"`
	CrossBorder      bool    `json:"crossBorder"        db:"cross_border"`
	Currency         string  `json:"currency"           db:"currency"`
	Status           string  `json:"status"             db:"status"`
	Notes            string  `json:"notes,omitempty"    db:"notes"`
	CreatedAt        string  `json:"createdAt" db:"created_at" dbcast:"timestamptz" dbdefault:"true"`
	UpdatedAt        string  `json:"updatedAt" db:"updated_at" dbcast:"timestamptz" dbdefault:"true"`
}

func (l LaneRate) GetID() string    { return l.ID }
func (l *LaneRate) SetID(id string) { l.ID = id }

// RecordNote is a note someone left on a desk record. Author is server-set.
type RecordNote struct {
	ID          string `json:"id"          db:"id" dbcast:"uuid"`
	SubjectType string `json:"subjectType" db:"subject_type"`
	SubjectKey  string `json:"subjectKey"  db:"subject_key"`
	Body        string `json:"body"        db:"body"`
	Author      string `json:"author"      db:"author"`
	CreatedAt   string `json:"createdAt" db:"created_at" dbcast:"timestamptz" dbdefault:"true"`
	UpdatedAt   string `json:"updatedAt" db:"updated_at" dbcast:"timestamptz" dbdefault:"true"`
}

func (n RecordNote) GetID() string    { return n.ID }
func (n *RecordNote) SetID(id string) { n.ID = id }

// ShipmentDocument is one required paper on one shipment.
type ShipmentDocument struct {
	ID          string `json:"id"                    db:"id" dbcast:"uuid"`
	ShipmentRef string `json:"shipmentRef"           db:"shipment_ref"`
	Name        string `json:"name"                  db:"name"`
	Status      string `json:"status"                db:"status"`
	Attachments string `json:"attachments,omitempty" db:"attachments"`
	Notes       string `json:"notes,omitempty"       db:"notes"`
	CreatedAt   string `json:"createdAt" db:"created_at" dbcast:"timestamptz" dbdefault:"true"`
	UpdatedAt   string `json:"updatedAt" db:"updated_at" dbcast:"timestamptz" dbdefault:"true"`
}

func (d ShipmentDocument) GetID() string    { return d.ID }
func (d *ShipmentDocument) SetID(id string) { d.ID = id }
