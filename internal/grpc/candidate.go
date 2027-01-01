package grpc

import (
	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/common"
)

// Candidate is a compute node a try can be given to.
type Candidate interface {
	// CandidateID names the compute node to clients and in logs.
	CandidateID() string
	// pick is the registry's pick counter at the moment this candidate was
	// last chosen for a try; 0 means never. Guarded by MemberRegistry.pickMu.
	pick() *uint64
}

// CandidateID is the member's id.
func (m *Member) CandidateID() string { return m.ID }

func (m *Member) pick() *uint64 { return &m.pickStamp }

// Endpoint is a compute node called at an address the operator lists. It is a
// candidate at all times, for its tenant and tags, by the tag rule of members.
// One Endpoint value serves all callouts: it is given by pointer and never
// changes but for its pickStamp.
type Endpoint struct {
	// Name is unique within the tenant. Clients see it as the member id; they
	// never see the URL.
	Name     string
	TenantID spi.TenantID
	Tags     []string
	URL      string
	// Login names how a caller proves itself to the platform the endpoint runs
	// on; the EndpointDialer reads it.
	Login string

	// pickStamp: see Candidate.
	pickStamp uint64
}

// CandidateID is the endpoint's name.
func (e *Endpoint) CandidateID() string { return e.Name }

func (e *Endpoint) pick() *uint64 { return &e.pickStamp }

// serves reports whether the endpoint is a candidate for a callout.
func (e *Endpoint) serves(tenant spi.TenantID, tagsCSV string) bool {
	return e.TenantID == tenant && common.TagsOverlap(e.Tags, tagsCSV)
}
