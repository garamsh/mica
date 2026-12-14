package egressapi

import "time"

// RecordsPath is where the gateway's records are served (ADR 0104 item 10): GET answers the
// Records after the epoch and sequence a client has read to, as the query's epoch and after, and
// DELETE with the same epoch and through forgets the records up to and including through, which a
// client sends once it keeps them. A read repeated after a lost answer returns the same records.
const RecordsPath = "/v1/records"

// SecretUse is the count of the values the gateway put in for one workspace's requests of one
// secret to one destination host in one minute (UTC). It holds no value, sealed value,
// placeholder, header, path or query (ADR 0081 item 8).
type SecretUse struct {
	Workspace string    `json:"workspace"`
	Secret    SecretRef `json:"secret"`
	Host      string    `json:"host"`
	Minute    time.Time `json:"minute"`
	Count     int64     `json:"count"`
}

// SealFailure is a secret a workspace binds whose sealed value the gateway could not open, or
// whose opened value it could not use, at At. Reason is the gateway's reason, which names neither
// the value nor the sealed bytes (ADR 0104 item 6).
type SealFailure struct {
	Workspace string    `json:"workspace"`
	Secret    SecretRef `json:"secret"`
	Reason    string    `json:"reason"`
	At        time.Time `json:"at"`
}

// Record is one numbered entry of the gateway's records, and holds exactly one of the counts.
type Record struct {
	Seq         int64        `json:"seq"`
	SecretUse   *SecretUse   `json:"secretUse,omitempty"`
	SealFailure *SealFailure `json:"sealFailure,omitempty"`
	LLMUsage    *LLMUsage    `json:"llmUsage,omitempty"`
	LLMLimit    *LLMLimit    `json:"llmLimit,omitempty"`
}

// Records is what the gateway answers at RecordsPath: its epoch, which changes when the gateway
// starts again and so numbers its records anew, and its records after the one asked for, oldest
// first. A client that asks with another epoch than the gateway's is answered every record it
// holds.
type Records struct {
	Epoch   string   `json:"epoch"`
	Records []Record `json:"records"`
}
