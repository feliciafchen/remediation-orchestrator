// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pipeline

import "net/netip"

// ClaimedNode is the pipeline's view of a NICo claimed instance as the
// screentest module validated it. The screentest module owns the type behind
// this one, and the touchless seam converts across because the touchless
// package cannot import the screentest module. Hostname is the node registry's
// name for the serial, never a label on the instance
type ClaimedNode struct {
	Serial     string
	MachineID  string
	InstanceID string
	// OverlayIP is the zero Addr until the instance has an overlay address
	OverlayIP netip.Addr
	Status    string
	Hostname  string
	ClaimID   string
	// The request and hold IDs are both empty for a manual claim
	ExternalValidationRequestID string
	ExternalValidationHoldID    string
	DataHall                    string
}
