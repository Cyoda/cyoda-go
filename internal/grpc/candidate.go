package grpc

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
