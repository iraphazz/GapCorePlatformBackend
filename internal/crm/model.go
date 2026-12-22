// Package crm is the sales CRM, modeled on RD Station CRM: funis (pipelines)
// with etapas (stages), negociações (deals), empresas (organizations),
// contatos (contacts), fontes, motivos de perda, tarefas and anotações.
//
// Every change also writes a crm_events row in the same transaction: it is the
// record's history, the audit trail and the feed integrations read from.
// Every query is scoped by the caller's company.
package crm

import (
	"context"
	"errors"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

// Person is a user of the company, as shown next to a record (responsável).
type Person struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Picture string `json:"picture,omitempty"`
}

// Ref is a compact link to another record.
type Ref struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ContactRef struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Phone string `json:"phone,omitempty"`
	Email string `json:"email,omitempty"`
}

type Stage struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Position int    `json:"position"`
}

type Pipeline struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Position int     `json:"position"`
	Stages   []Stage `json:"stages"`
}

type Contact struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	Email        string         `json:"email,omitempty"`
	Phone        string         `json:"phone,omitempty"`
	JobTitle     string         `json:"jobTitle,omitempty"`
	Organization *Ref           `json:"organization"`
	Owner        *Person        `json:"owner"`
	OpenDeals    int            `json:"openDeals"`
	Custom       map[string]any `json:"custom"`
	// FilledBy: field → integration that filled it automatically.
	FilledBy  map[string]string `json:"filledBy"`
	CreatedAt time.Time         `json:"createdAt"`
	UpdatedAt time.Time         `json:"updatedAt"`
}

type Organization struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	LegalName  string            `json:"legalName,omitempty"`
	CNPJ       string            `json:"cnpj,omitempty"`
	Email      string            `json:"email,omitempty"`
	Phone      string            `json:"phone,omitempty"`
	Website    string            `json:"website,omitempty"`
	Segment    string            `json:"segment,omitempty"`
	Address    string            `json:"address,omitempty"`
	City       string            `json:"city,omitempty"`
	State      string            `json:"state,omitempty"`
	Owner      *Person           `json:"owner"`
	Contacts   int               `json:"contacts"`
	OpenDeals  int               `json:"openDeals"`
	Custom     map[string]any    `json:"custom"`
	FilledBy   map[string]string `json:"filledBy"`
	EnrichedAt *time.Time        `json:"enrichedAt"`
	CreatedAt  time.Time         `json:"createdAt"`
	UpdatedAt  time.Time         `json:"updatedAt"`
}

type Status string

const (
	StatusOpen Status = "open"
	StatusWon  Status = "won"
	StatusLost Status = "lost"
)

type Deal struct {
	ID              string         `json:"id"`
	PipelineID      string         `json:"pipelineId"`
	StageID         string         `json:"stageId"`
	Title           string         `json:"title"`
	ValueCents      int64          `json:"valueCents"`
	Contact         *ContactRef    `json:"contact"`
	Organization    *Ref           `json:"organization"`
	Owner           *Person        `json:"owner"`
	Source          *Ref           `json:"source"`
	Rating          int            `json:"rating"`
	Status          Status         `json:"status"`
	LossReason      *Ref           `json:"lossReason"`
	LostNote        string         `json:"lostNote,omitempty"`
	ExpectedCloseOn *string        `json:"expectedCloseOn"` // YYYY-MM-DD
	Position        float64        `json:"position"`
	StageChangedAt  time.Time      `json:"stageChangedAt"`
	ClosedAt        *time.Time     `json:"closedAt"`
	CreatedAt       time.Time      `json:"createdAt"`
	UpdatedAt       time.Time      `json:"updatedAt"`
	Custom          map[string]any `json:"custom"`
	// NextTask is the earliest open task of the deal (nil = nothing scheduled).
	NextTask *TaskBrief `json:"nextTask"`
	Products int        `json:"products"`
}

// TaskBrief is the next thing to do in a negotiation, shown on its card.
type TaskBrief struct {
	ID    string    `json:"id"`
	Title string    `json:"title"`
	Kind  string    `json:"kind"`
	DueAt time.Time `json:"dueAt"`
}

// Event is one line of a record's history.
type Event struct {
	ID        int64          `json:"id"`
	Type      string         `json:"type"`
	ActorKind string         `json:"actorKind"`
	ActorName string         `json:"actorName"`
	Data      map[string]any `json:"data"`
	CreatedAt time.Time      `json:"createdAt"`
}

type Note struct {
	ID        string    `json:"id"`
	Body      string    `json:"body"`
	AuthorID  string    `json:"authorId,omitempty"`
	Author    string    `json:"author"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"createdAt"`
}

/* ── Inputs ─────────────────────────────────────────────────────────────── */

// ContactFields are a contact's editable fields. In a change, nil = keep and
// "" = clear (except Name, which can't be cleared).
type ContactFields struct {
	Name           *string `json:"name"`
	Email          *string `json:"email"`
	Phone          *string `json:"phone"`
	JobTitle       *string `json:"jobTitle"`
	OrganizationID *string `json:"organizationId"`
	OwnerID        *string `json:"ownerId"`
	// Custom: custom field key → value (null removes it).
	Custom map[string]any `json:"custom"`
}

type OrganizationFields struct {
	Name      *string        `json:"name"`
	LegalName *string        `json:"legalName"`
	CNPJ      *string        `json:"cnpj"`
	Email     *string        `json:"email"`
	Phone     *string        `json:"phone"`
	Website   *string        `json:"website"`
	Segment   *string        `json:"segment"`
	Address   *string        `json:"address"`
	City      *string        `json:"city"`
	State     *string        `json:"state"`
	OwnerID   *string        `json:"ownerId"`
	Custom    map[string]any `json:"custom"`
}

// NewDeal is the quick create: a client (existing or new) and what is being
// sold. Everything else is optional and can be filled in later.
type NewDeal struct {
	Title           string              `json:"title"`
	ValueCents      int64               `json:"valueCents"`
	PipelineID      string              `json:"pipelineId"`
	StageID         string              `json:"stageId"`
	ContactID       string              `json:"contactId"`
	Contact         *ContactFields      `json:"contact"` // creates a contact
	OrganizationID  string              `json:"organizationId"`
	Organization    *OrganizationFields `json:"organization"` // creates an organization
	OwnerID         string              `json:"ownerId"`
	SourceID        string              `json:"sourceId"`
	ExpectedCloseOn string              `json:"expectedCloseOn"`
	Rating          int                 `json:"rating"`
	Custom          map[string]any      `json:"custom"`
}

// DealChange: nil = keep, "" = clear for optional links.
type DealChange struct {
	Title           *string        `json:"title"`
	ValueCents      *int64         `json:"valueCents"`
	StageID         *string        `json:"stageId"`
	Position        *float64       `json:"position"`
	ContactID       *string        `json:"contactId"`
	OrganizationID  *string        `json:"organizationId"`
	OwnerID         *string        `json:"ownerId"`
	SourceID        *string        `json:"sourceId"`
	ExpectedCloseOn *string        `json:"expectedCloseOn"`
	Rating          *int           `json:"rating"`
	Custom          map[string]any `json:"custom"`
}

type DealFilter struct {
	PipelineID     string
	Status         Status // empty = all
	OwnerID        string // sellers only see their own
	ContactID      string
	OrganizationID string
	SourceID       string
	MinRating      int
	// Attention: "no_task" (nothing scheduled) | "overdue" (a task is late) | "stale" (no stage change in 7+ days)
	Attention string
	Query     string
	Limit     int
}

type ListFilter struct {
	Query          string
	OwnerID        string
	OrganizationID string
	Limit          int
	Offset         int
}

/* ── Errors ─────────────────────────────────────────────────────────────── */

var (
	ErrNotFound       = errors.New("not found")
	ErrInvalidRef     = errors.New("referenced record not in this company")
	ErrDuplicateCNPJ  = errors.New("cnpj already registered")
	ErrNotOpen        = errors.New("deal is not open")
	ErrInvalidField   = errors.New("invalid field")
	ErrNothingChanged = errors.New("nothing to change")
)

// FieldError says which input field is wrong, in pt-BR for the user.
type FieldError struct {
	Field   string
	Message string
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Message }
func (e *FieldError) Unwrap() error { return ErrInvalidField }

/* ── Store ──────────────────────────────────────────────────────────────── */

// Actor is who makes a change, recorded in crm_events: a person, or an
// integration (Integration = its id, Name = its label, e.g. "Receita Federal").
type Actor struct {
	UserID      string
	Name        string
	Integration string
	// Automation: the rule acting (actor_kind 'system'); its events never
	// trigger that same rule again.
	Automation string
}

func actorOf(u auth.User) Actor { return Actor{UserID: u.ID, Name: u.Name} }

// Store is scoped by company on every call.
type Store interface {
	EnsureDefaults(ctx context.Context, companyID string) error
	Pipelines(ctx context.Context, companyID string) ([]Pipeline, error)
	Sources(ctx context.Context, companyID string) ([]Ref, error)
	LossReasons(ctx context.Context, companyID string) ([]Ref, error)
	Users(ctx context.Context, companyID string) ([]Person, error)

	Deals(ctx context.Context, companyID string, f DealFilter) ([]Deal, error)
	Deal(ctx context.Context, companyID, id string) (Deal, error)
	CreateDeal(ctx context.Context, companyID string, a Actor, n NewDeal) (Deal, error)
	UpdateDeal(ctx context.Context, companyID string, a Actor, id string, c DealChange) (Deal, error)
	SetDealStatus(ctx context.Context, companyID string, a Actor, id string, s Status, lossReasonID, note string) (Deal, error)
	// ownerID, when set, restricts the change to that owner's deals.
	SetDealDeleted(ctx context.Context, companyID string, a Actor, id string, deleted bool, ownerID string) error

	Contacts(ctx context.Context, companyID string, f ListFilter) ([]Contact, error)
	Contact(ctx context.Context, companyID, id string) (Contact, error)
	CreateContact(ctx context.Context, companyID string, a Actor, f ContactFields) (Contact, error)
	UpdateContact(ctx context.Context, companyID string, a Actor, id string, f ContactFields) (Contact, error)
	SetContactDeleted(ctx context.Context, companyID string, a Actor, id string, deleted bool) error

	Organizations(ctx context.Context, companyID string, f ListFilter) ([]Organization, error)
	Organization(ctx context.Context, companyID, id string) (Organization, error)
	CreateOrganization(ctx context.Context, companyID string, a Actor, f OrganizationFields) (Organization, error)
	UpdateOrganization(ctx context.Context, companyID string, a Actor, id string, f OrganizationFields) (Organization, error)
	SetOrganizationDeleted(ctx context.Context, companyID string, a Actor, id string, deleted bool) error

	Events(ctx context.Context, companyID, entityType, entityID string) ([]Event, error)
	Notes(ctx context.Context, companyID, entityType, entityID string) ([]Note, error)
	AddNote(ctx context.Context, companyID string, a Actor, entityType, entityID, body string) (Note, error)

	// Intake brings one outside record in (see intake.go).
	Intake(ctx context.Context, companyID string, o IntakeOptions, r Record, valueCents int64) (IntakeResult, error)

	// FillOrganization writes integration data into empty fields only.
	FillOrganization(ctx context.Context, companyID string, a Actor, id string, f OrganizationFields) ([]string, error)

	// Home: ownerID filters for sellers; userID is whose agenda to show.
	Home(ctx context.Context, companyID, ownerID, userID string, from, to time.Time, buckets int) (HomeData, bool, error)
}
