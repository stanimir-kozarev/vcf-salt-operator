/*
SPDX-License-Identifier: MIT-0
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PendingStep is a Salt job the operator dispatched and reads on a later pass.
type PendingStep struct {
	// function is the Salt function of the job, such as test.ping.
	Function string `json:"function"`

	// jid is the Salt job ID.
	JID string `json:"jid"`

	// since is when the job was dispatched.
	Since metav1.Time `json:"since"`

	// masterSeen is the Salt master's last presence record in RaaS at dispatch.
	// +optional
	MasterSeen string `json:"masterSeen,omitempty"`
}

// HighstateResult is the outcome of the last highstate the operator ran.
type HighstateResult struct {
	// jid is the Salt job ID of the highstate.
	// +optional
	JID string `json:"jid,omitempty"`

	// status is Running, Success or Failed.
	// +optional
	Status string `json:"status,omitempty"`

	// time is when the result was recorded.
	// +optional
	Time *metav1.Time `json:"time,omitempty"`

	// failedCount is the number of states that failed.
	// +optional
	FailedCount *int32 `json:"failedCount,omitempty"`

	// failedStates lists the IDs of the states that failed, comma separated.
	// +optional
	FailedStates string `json:"failedStates,omitempty"`
}

// SaltMinionStatus is the operator's record of a VM's Salt minion. Only the operator writes it.
type SaltMinionStatus struct {
	// health summarises the record for Argo CD and people: Healthy, Progressing or Degraded,
	// followed by a reason. The VM carries the same value in the salt.vcf.io/health annotation.
	// +optional
	Health string `json:"health,omitempty"`

	// minionID is the Salt minion ID of the VM.
	// +optional
	MinionID string `json:"minionID,omitempty"`

	// matchMethod is how the key was matched: preseed, or name under discovery, where the pending key is the minion ID.
	// +optional
	MatchMethod string `json:"matchMethod,omitempty"`

	// keyStatus is Preseeded, TimedOut, Accepted, Failed, Deleted or DeleteFailed.
	// +optional
	KeyStatus string `json:"keyStatus,omitempty"`

	// acceptedAt is when the key was accepted, the start of the bootstrap clock.
	// +optional
	AcceptedAt *metav1.Time `json:"acceptedAt,omitempty"`

	// keyCleared is true once the private key was removed from the VM's bootstrap Secret.
	// +optional
	KeyCleared bool `json:"keyCleared,omitempty"`

	// publicKeys lists the public keys the operator sent to the master for this VM, newest last.
	// +optional
	PublicKeys []string `json:"publicKeys,omitempty"`

	// staleKeySince is when the operator first saw a key it did not send accepted for the minion ID.
	// +optional
	StaleKeySince *metav1.Time `json:"staleKeySince,omitempty"`

	// saltStatus is the bootstrap step reached, such as Pinged, KeyProven, PillarRefreshed, Ready, Failed/Ping or Failed/KeyProof.
	// +optional
	SaltStatus string `json:"saltStatus,omitempty"`

	// ready is true when the last highstate succeeded for the current intent.
	// +optional
	Ready *bool `json:"ready,omitempty"`

	// intentHash is the hash of the VM's Salt intent the last highstate ran for.
	// +optional
	IntentHash string `json:"intentHash,omitempty"`

	// highstate is the last highstate the operator ran.
	// +optional
	Highstate HighstateResult `json:"highstate,omitempty"`

	// probeJID is the last test.ping sent to a preseeded minion whose VM shows no IP yet.
	// +optional
	ProbeJID string `json:"probeJID,omitempty"`

	// probeAt is when the operator sent probeJID.
	// +optional
	ProbeAt *metav1.Time `json:"probeAt,omitempty"`

	// pendingStep is a dispatched job whose answer the operator has not read yet.
	// +optional
	PendingStep *PendingStep `json:"pendingStep,omitempty"`

	// retryHandled is the value of the VM's salt.vcf.io/retry-request annotation already acted on.
	// +optional
	RetryHandled string `json:"retryHandled,omitempty"`

	// bulkRetryHandled is the SaltKeyConfig bulk retry token already acted on.
	// +optional
	BulkRetryHandled string `json:"bulkRetryHandled,omitempty"`
}

// SaltMinion is the operator's record of one VirtualMachine's Salt minion: key, bootstrap and
// highstate evidence. It has the VM's name, is owned by the VM and is removed with it. Teams can
// read it, only the operator writes it.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=sm
// +kubebuilder:printcolumn:name="Minion",type=string,JSONPath=".status.minionID"
// +kubebuilder:printcolumn:name="Key",type=string,JSONPath=".status.keyStatus"
// +kubebuilder:printcolumn:name="Salt",type=string,JSONPath=".status.saltStatus"
// +kubebuilder:printcolumn:name="Highstate",type=string,JSONPath=".status.highstate.status"
// +kubebuilder:printcolumn:name="Health",type=string,JSONPath=".status.health",priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
type SaltMinion struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +optional
	Status SaltMinionStatus `json:"status,omitempty"`
}

// SaltMinionList contains a list of SaltMinion.
// +kubebuilder:object:root=true
type SaltMinionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SaltMinion `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SaltMinion{}, &SaltMinionList{})
}
