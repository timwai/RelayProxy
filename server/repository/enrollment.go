package repository

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
)

const (
	EnrollmentPending  = "pending"
	EnrollmentApproved = "approved"
	EnrollmentRejected = "rejected"
	EnrollmentRevoked  = "revoked"
)

type DeviceIdentityObservation struct {
	Fingerprint           string
	InstallationID        string
	PublicKey             []byte
	DeviceName            string
	Platform              string
	Arch                  string
	ClientVersion         string
	RequestedCapabilities []string
}

type DeviceAuthorization struct {
	State                string
	RequestID            string
	DeviceID             string
	OwnerUserID          string
	IdentityID           string
	IdentityName         string
	PolicyRevision       int64
	ApprovedCapabilities []string
	RDPTargets           []*RDPTarget
}

type EnrollmentRequest struct {
	ID                    string     `json:"id"`
	IdentityID            string     `json:"identityId,omitempty"`
	IdentityName          string     `json:"identityName,omitempty"`
	Fingerprint           string     `json:"fingerprint"`
	InstallationID        string     `json:"installationId"`
	DeviceName            string     `json:"deviceName"`
	Platform              string     `json:"platform"`
	Arch                  string     `json:"arch"`
	ClientVersion         string     `json:"clientVersion"`
	RequestedCapabilities []string   `json:"requestedCapabilities"`
	State                 string     `json:"state"`
	FirstSeenAt           time.Time  `json:"firstSeenAt"`
	LastSeenAt            time.Time  `json:"lastSeenAt"`
	ReviewedAt            *time.Time `json:"reviewedAt,omitempty"`
	ReviewedBy            string     `json:"reviewedBy,omitempty"`
	RejectionReason       string     `json:"rejectionReason,omitempty"`
}

// ObserveDeviceIdentity records an authenticated public-key identity and
// returns its server-controlled approval state. It never approves a device.
func (db *DB) ObserveDeviceIdentity(observation DeviceIdentityObservation) (*DeviceAuthorization, error) {
	if observation.Fingerprint == "" || observation.InstallationID == "" || len(observation.PublicKey) == 0 {
		return nil, errors.New("incomplete device identity")
	}
	requested, err := encodeCapabilities(observation.RequestedCapabilities)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var deviceID sql.NullString
	var installationID, status string
	var publicKey []byte
	err = tx.QueryRow(`SELECT device_id, installation_id, public_key, status FROM device_identities WHERE fingerprint = ?`, observation.Fingerprint).
		Scan(&deviceID, &installationID, &publicKey, &status)
	if err == nil {
		if installationID != observation.InstallationID || !bytes.Equal(publicKey, observation.PublicKey) {
			return nil, errors.New("device identity metadata does not match its first observation")
		}
		switch status {
		case EnrollmentApproved:
			if !deviceID.Valid || deviceID.String == "" {
				return nil, errors.New("approved identity has no device")
			}
			var state, capabilities string
			var owner sql.NullString
			if err := tx.QueryRow(`SELECT approval_state, approved_capabilities, owner_user_id FROM devices WHERE id = ?`, deviceID.String).
				Scan(&state, &capabilities, &owner); err != nil {
				return nil, err
			}
			approved, err := decodeCapabilities(capabilities)
			if err != nil {
				return nil, err
			}
			// Capability declarations describe what this Agent instance can
			// actually serve now. Keep them fresh after enrollment so an upgraded
			// Agent can request additional administrator-approved roles, while a
			// locally disabled role is not advertised as available merely because
			// it was approved in the past.
			if _, err := tx.Exec(`UPDATE devices SET name = ?, platform = ?, arch = ?,
				client_version = ?, requested_capabilities = ?, updated_at = ?
				WHERE id = ? AND approval_state = ?`,
				fallbackDeviceName(observation.DeviceName), observation.Platform, observation.Arch,
				observation.ClientVersion, requested, now, deviceID.String, EnrollmentApproved); err != nil {
				return nil, err
			}
			effective := filterApprovedCapabilities(approved, observation.RequestedCapabilities)
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			authorization := &DeviceAuthorization{
				State: state, DeviceID: deviceID.String, OwnerUserID: owner.String,
				ApprovedCapabilities: effective,
			}
			if slices.Contains(effective, "rdp.controller") {
				authorization.RDPTargets, err = db.ListRDPTargetsForController(deviceID.String)
				if err != nil {
					return nil, fmt.Errorf("list approved RDP targets: %w", err)
				}
			}
			return authorization, nil
		case EnrollmentRejected, EnrollmentRevoked:
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return &DeviceAuthorization{State: status, DeviceID: deviceID.String}, nil
		case EnrollmentPending:
			// Metadata is refreshed below so the administrator sees the latest
			// name/version while one fingerprint still maps to one request.
		default:
			return nil, fmt.Errorf("unsupported identity state %q", status)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	} else {
		if _, err := tx.Exec(`INSERT INTO device_identities
			(fingerprint, device_id, installation_id, public_key, status, created_at, updated_at)
			VALUES (?, NULL, ?, ?, ?, ?, ?)`, observation.Fingerprint, observation.InstallationID,
			observation.PublicKey, EnrollmentPending, now, now); err != nil {
			return nil, err
		}
	}

	requestID := "enr_" + uuid.NewString()
	if _, err := tx.Exec(`INSERT INTO device_enrollment_requests
		(id, fingerprint, installation_id, public_key, device_name, platform, arch, client_version,
		 requested_capabilities, state, first_seen_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(fingerprint) DO UPDATE SET
			device_name = excluded.device_name,
			platform = excluded.platform,
			arch = excluded.arch,
			client_version = excluded.client_version,
			requested_capabilities = excluded.requested_capabilities,
			last_seen_at = excluded.last_seen_at`,
		requestID, observation.Fingerprint, observation.InstallationID, observation.PublicKey,
		fallbackDeviceName(observation.DeviceName), observation.Platform, observation.Arch,
		observation.ClientVersion, requested, EnrollmentPending, now, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE device_identities SET updated_at = ? WHERE fingerprint = ?`, now, observation.Fingerprint); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(`SELECT id FROM device_enrollment_requests WHERE fingerprint = ?`, observation.Fingerprint).Scan(&requestID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &DeviceAuthorization{State: EnrollmentPending, RequestID: requestID}, nil
}

func (db *DB) IsDeviceIdentityApproved(fingerprint, deviceID string) bool {
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM device_identities i
		JOIN devices d ON d.id = i.device_id
		WHERE i.fingerprint = ? AND i.device_id = ? AND i.status = 'approved' AND d.approval_state = 'approved'`,
		fingerprint, deviceID).Scan(&count)
	return err == nil && count == 1
}

func (db *DB) ListEnrollmentRequests(state string) ([]*EnrollmentRequest, error) {
	return db.ListEnrollmentRequestsForIdentity(state, "")
}

func (db *DB) ListEnrollmentRequestsForIdentity(state, identityID string) ([]*EnrollmentRequest, error) {
	query := `SELECT request.id, COALESCE(request.identity_id, ''), COALESCE(identity.name, ''),
		request.fingerprint, request.installation_id, request.device_name, request.platform, request.arch, request.client_version,
		request.requested_capabilities, request.state, request.first_seen_at, request.last_seen_at,
		request.reviewed_at, request.reviewed_by, request.rejection_reason
		FROM device_enrollment_requests request LEFT JOIN identities identity ON identity.id = request.identity_id`
	var args []any
	if state != "" {
		query += ` WHERE request.state = ?`
		args = append(args, state)
	}
	if identityID != "" {
		if len(args) == 0 {
			query += ` WHERE`
		} else {
			query += ` AND`
		}
		query += ` request.identity_id = ?`
		args = append(args, identityID)
	}
	query += ` ORDER BY request.last_seen_at DESC`
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	requests := make([]*EnrollmentRequest, 0)
	for rows.Next() {
		var item EnrollmentRequest
		var capabilities string
		var reviewedAt sql.NullTime
		var reviewedBy, reason sql.NullString
		if err := rows.Scan(&item.ID, &item.IdentityID, &item.IdentityName, &item.Fingerprint, &item.InstallationID, &item.DeviceName,
			&item.Platform, &item.Arch, &item.ClientVersion, &capabilities, &item.State,
			&item.FirstSeenAt, &item.LastSeenAt, &reviewedAt, &reviewedBy, &reason); err != nil {
			return nil, err
		}
		item.RequestedCapabilities, err = decodeCapabilities(capabilities)
		if err != nil {
			return nil, err
		}
		if reviewedAt.Valid {
			item.ReviewedAt = &reviewedAt.Time
		}
		item.ReviewedBy, item.RejectionReason = reviewedBy.String, reason.String
		requests = append(requests, &item)
	}
	return requests, rows.Err()
}

func (db *DB) ApproveEnrollment(requestID, reviewerID string, capabilities []string) (*Device, error) {
	return db.ApproveEnrollmentForIdentity(requestID, reviewerID, "", capabilities)
}

func (db *DB) ApproveEnrollmentForIdentity(requestID, reviewerID, allowedIdentityID string, capabilities []string) (*Device, error) {
	if requestID == "" || reviewerID == "" {
		return nil, errors.New("request id and reviewer id are required")
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var request EnrollmentRequest
	var publicKey []byte
	var requestedRaw string
	err = tx.QueryRow(`SELECT COALESCE(identity_id, ''), fingerprint, installation_id, public_key, device_name, platform, arch,
		client_version, requested_capabilities, state FROM device_enrollment_requests WHERE id = ?`, requestID).
		Scan(&request.IdentityID, &request.Fingerprint, &request.InstallationID, &publicKey, &request.DeviceName, &request.Platform,
			&request.Arch, &request.ClientVersion, &requestedRaw, &request.State)
	if err != nil {
		return nil, err
	}
	if request.State != EnrollmentPending {
		return nil, fmt.Errorf("enrollment is %s, not pending", request.State)
	}
	if request.IdentityID == "" && allowedIdentityID != "" {
		return nil, errors.New("enrollment has no identity")
	}
	if allowedIdentityID != "" && request.IdentityID != allowedIdentityID {
		return nil, sql.ErrNoRows
	}
	requested, err := decodeCapabilities(requestedRaw)
	if err != nil {
		return nil, err
	}
	approved := filterApprovedCapabilities(capabilities, requested)
	if len(approved) == 0 {
		return nil, errors.New("at least one requested capability must be approved")
	}
	now := time.Now().UTC()

	var existingDeviceID sql.NullString
	var identityState string
	if err := tx.QueryRow(`SELECT device_id, status FROM device_identities WHERE fingerprint = ?`, request.Fingerprint).
		Scan(&existingDeviceID, &identityState); err != nil {
		return nil, err
	}
	if identityState == EnrollmentApproved {
		if !existingDeviceID.Valid || existingDeviceID.String == "" {
			return nil, errors.New("approved identity has no device")
		}
		return approveAdditionalCapabilities(tx, requestID, reviewerID, existingDeviceID.String, requested, approved, now)
	}
	if identityState != EnrollmentPending {
		return nil, fmt.Errorf("device identity is %s, not pending", identityState)
	}
	if err := validateCapabilityDependencies(approved); err != nil {
		return nil, err
	}
	approvedRaw, err := encodeCapabilities(approved)
	if err != nil {
		return nil, err
	}
	deniedRaw, err := encodeCapabilities(capabilitiesExcept(requested, approved))
	if err != nil {
		return nil, err
	}
	ownerUserID := reviewerID
	if err := tx.QueryRow(`SELECT user_id FROM identity_memberships WHERE identity_id = ?
		ORDER BY CASE role WHEN 'owner' THEN 0 ELSE 1 END, created_at LIMIT 1`, request.IdentityID).Scan(&ownerUserID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	device := &Device{
		ID: "dev_" + uuid.NewString(), OwnerUserID: ownerUserID, Name: request.DeviceName,
		Fingerprint: request.Fingerprint, InstallationID: request.InstallationID,
		Platform: request.Platform, Arch: request.Arch, ClientVersion: request.ClientVersion,
		ApprovalState: EnrollmentApproved, RequestedCapabilities: requested,
		ApprovedCapabilities: approved, CreatedAt: now, UpdatedAt: now, Enabled: true,
		DeviceMode: modeForCapabilities(approved),
	}
	if _, err := tx.Exec(`INSERT INTO devices
		(id, owner_user_id, identity_id, name, public_key_fingerprint, installation_id, platform, arch, client_version,
		 approval_state, requested_capabilities, approved_capabilities, denied_capabilities, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, device.ID, ownerUserID, nullableString(request.IdentityID), device.Name,
		device.Fingerprint, device.InstallationID, device.Platform, device.Arch, device.ClientVersion,
		EnrollmentApproved, requestedRaw, approvedRaw, deniedRaw, now, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE device_identities SET device_id = ?, status = ?, updated_at = ? WHERE fingerprint = ? AND status = ?`,
		device.ID, EnrollmentApproved, now, request.Fingerprint, EnrollmentPending); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE device_enrollment_requests SET state = ?, reviewed_at = ?, reviewed_by = ? WHERE id = ? AND state = ?`,
		EnrollmentApproved, now, reviewerID, requestID, EnrollmentPending); err != nil {
		return nil, err
	}
	for _, capability := range approved {
		if _, err := tx.Exec(`INSERT INTO device_grants (device_id, capability, granted_by, granted_at) VALUES (?, ?, ?, ?)`,
			device.ID, capability, reviewerID, now); err != nil {
			return nil, err
		}
	}
	if slices.Contains(approved, "rdp.host") {
		if _, err := tx.Exec(`INSERT INTO rdp_services
			(id, device_id, name, target_host, target_port, enabled, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, TRUE, ?, ?)`,
			"rdpsvc_"+uuid.NewString(), device.ID, device.Name, "127.0.0.1", 3389, now, now); err != nil {
			return nil, err
		}
	}
	if err := insertAuthorizationAudit(tx, "device.approve", reviewerID, "device", device.ID,
		map[string]any{"enrollmentId": requestID, "fingerprint": request.Fingerprint, "capabilities": approved}, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return device, nil
}

func approveAdditionalCapabilities(tx *sql.Tx, requestID, reviewerID, deviceID string, requested, selected []string, now time.Time) (*Device, error) {
	var device Device
	var owner sql.NullString
	var lastSeen sql.NullTime
	var requestedRaw, approvedRaw, deniedRaw string
	if err := tx.QueryRow(`SELECT id, owner_user_id, name, public_key_fingerprint, installation_id,
		platform, arch, client_version, approval_state, requested_capabilities,
		approved_capabilities, denied_capabilities, last_seen_at, created_at, updated_at
		FROM devices WHERE id = ?`, deviceID).Scan(
		&device.ID, &owner, &device.Name, &device.Fingerprint, &device.InstallationID,
		&device.Platform, &device.Arch, &device.ClientVersion, &device.ApprovalState,
		&requestedRaw, &approvedRaw, &deniedRaw, &lastSeen, &device.CreatedAt, &device.UpdatedAt); err != nil {
		return nil, err
	}
	if device.ApprovalState != EnrollmentApproved {
		return nil, fmt.Errorf("device is %s, not approved", device.ApprovalState)
	}
	currentRequested, err := decodeCapabilities(requestedRaw)
	if err != nil {
		return nil, err
	}
	previous, err := decodeCapabilities(approvedRaw)
	if err != nil {
		return nil, err
	}
	previousDenied, err := decodeCapabilities(deniedRaw)
	if err != nil {
		return nil, err
	}
	merged := normalizeCapabilities(append(append([]string(nil), previous...), selected...))
	if err := validateCapabilityDependencies(merged); err != nil {
		return nil, err
	}
	mergedRaw, err := encodeCapabilities(merged)
	if err != nil {
		return nil, err
	}
	denied := normalizeCapabilities(append(previousDenied, capabilitiesExcept(requested, selected)...))
	denied = capabilitiesExcept(denied, merged)
	deniedRaw, err = encodeCapabilities(denied)
	if err != nil {
		return nil, err
	}
	result, err := tx.Exec(`UPDATE devices SET approved_capabilities = ?, denied_capabilities = ?, updated_at = ?
		WHERE id = ? AND approval_state = ?`, mergedRaw, deniedRaw, now, deviceID, EnrollmentApproved)
	if err != nil {
		return nil, err
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		if err != nil {
			return nil, err
		}
		return nil, sql.ErrNoRows
	}
	if _, err := tx.Exec(`UPDATE device_enrollment_requests
		SET state = ?, reviewed_at = ?, reviewed_by = ?, rejection_reason = NULL
		WHERE id = ? AND state = ?`, EnrollmentApproved, now, reviewerID, requestID, EnrollmentPending); err != nil {
		return nil, err
	}
	effective := filterApprovedCapabilities(merged, currentRequested)
	if err := replaceDeviceRuntimeGrants(tx, deviceID, effective, now); err != nil {
		return nil, err
	}
	if err := syncDeviceRDPService(tx, deviceID, device.Name, effective, now); err != nil {
		return nil, err
	}
	if err := insertAuthorizationAudit(tx, "device.capabilities.approve", reviewerID, "device", deviceID,
		map[string]any{"enrollmentId": requestID, "requested": requested, "approved": selected, "before": previous, "after": merged}, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	device.OwnerUserID = owner.String
	device.RequestedCapabilities = currentRequested
	device.ApprovedCapabilities = merged
	device.DeviceMode = modeForCapabilities(merged)
	device.Enabled = true
	device.UpdatedAt = now
	if lastSeen.Valid {
		value := lastSeen.Time
		device.LastSeenAt = &value
	}
	return &device, nil
}

// PendingEnrollmentDeviceIDForIdentity returns the already-approved device
// associated with an incremental capability request. Initial enrollment has no
// device ID yet and therefore needs no active-session invalidation.
func (db *DB) PendingEnrollmentDeviceIDForIdentity(requestID, allowedIdentityID string) (string, error) {
	var deviceID sql.NullString
	var identityID string
	err := db.QueryRow(`SELECT identity.device_id, COALESCE(request.identity_id, '')
		FROM device_enrollment_requests request
		JOIN device_identities identity ON identity.fingerprint = request.fingerprint
		WHERE request.id = ? AND request.state = ?`, requestID, EnrollmentPending).Scan(&deviceID, &identityID)
	if err != nil {
		return "", err
	}
	if allowedIdentityID != "" && identityID != allowedIdentityID {
		return "", sql.ErrNoRows
	}
	return deviceID.String, nil
}

func (db *DB) RejectEnrollment(requestID, reviewerID, reason string) error {
	return db.RejectEnrollmentForIdentity(requestID, reviewerID, "", reason)
}

func (db *DB) RejectEnrollmentForIdentity(requestID, reviewerID, allowedIdentityID, reason string) error {
	return db.reviewEnrollment(requestID, reviewerID, allowedIdentityID, reason, EnrollmentRejected)
}

func (db *DB) reviewEnrollment(requestID, reviewerID, allowedIdentityID, reason, state string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var fingerprint, identityID, requestCapabilitiesRaw string
	var deviceID sql.NullString
	var identityState string
	if err := tx.QueryRow(`SELECT request.fingerprint, COALESCE(request.identity_id, ''), request.requested_capabilities,
			identity.device_id, identity.status
		FROM device_enrollment_requests request
		JOIN device_identities identity ON identity.fingerprint = request.fingerprint
		WHERE request.id = ? AND request.state = 'pending'`, requestID).
		Scan(&fingerprint, &identityID, &requestCapabilitiesRaw, &deviceID, &identityState); err != nil {
		return err
	}
	if allowedIdentityID != "" && identityID != allowedIdentityID {
		return sql.ErrNoRows
	}
	now := time.Now().UTC()
	if _, err := tx.Exec(`UPDATE device_enrollment_requests SET state = ?, reviewed_at = ?, reviewed_by = ?, rejection_reason = ? WHERE id = ?`,
		state, now, reviewerID, reason, requestID); err != nil {
		return err
	}
	if identityState != EnrollmentApproved || !deviceID.Valid {
		if _, err := tx.Exec(`UPDATE device_identities SET status = ?, updated_at = ? WHERE fingerprint = ?`, state, now, fingerprint); err != nil {
			return err
		}
	}
	action, targetType, targetID := "device.reject", "enrollment", requestID
	if identityState == EnrollmentApproved && deviceID.Valid {
		action, targetType, targetID = "device.capabilities.reject", "device", deviceID.String
		if state == EnrollmentRejected {
			var approvedRaw, deniedRaw string
			if err := tx.QueryRow(`SELECT approved_capabilities, denied_capabilities FROM devices WHERE id = ?`, deviceID.String).
				Scan(&approvedRaw, &deniedRaw); err != nil {
				return err
			}
			rejected, err := decodeCapabilities(requestCapabilitiesRaw)
			if err != nil {
				return err
			}
			approved, err := decodeCapabilities(approvedRaw)
			if err != nil {
				return err
			}
			denied, err := decodeCapabilities(deniedRaw)
			if err != nil {
				return err
			}
			denied = capabilitiesExcept(normalizeCapabilities(append(denied, rejected...)), approved)
			encoded, err := encodeCapabilities(denied)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE devices SET denied_capabilities = ?, updated_at = ? WHERE id = ?`,
				encoded, now, deviceID.String); err != nil {
				return err
			}
		}
	}
	if err := insertAuthorizationAudit(tx, action, reviewerID, targetType, targetID,
		map[string]any{"enrollmentId": requestID, "fingerprint": fingerprint, "reason": reason}, now); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) RevokeDevice(deviceID, reviewerID, reason string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	result, err := tx.Exec(`UPDATE devices SET approval_state = ?, updated_at = ? WHERE id = ? AND approval_state = ?`,
		EnrollmentRevoked, now, deviceID, EnrollmentApproved)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errors.New("approved device not found")
	}
	if _, err := tx.Exec(`UPDATE device_identities SET status = ?, updated_at = ? WHERE device_id = ?`, EnrollmentRevoked, now, deviceID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM rdp_access_grants WHERE controller_device_id = ? OR target_device_id = ?`, deviceID, deviceID); err != nil {
		return err
	}
	if err := insertAuthorizationAudit(tx, "device.revoke", reviewerID, "device", deviceID,
		map[string]any{"reason": reason}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateDeviceCapabilities replaces the server-approved capabilities for an
// already approved device. A device can only receive capabilities it declared
// during its authenticated enrollment; removing every capability is rejected
// so that a fully disabled device has the explicit revoked state instead.
// Callers must invalidate the active session after the transaction commits so
// the next handshake receives the new grant set.
func (db *DB) UpdateDeviceCapabilities(deviceID, reviewerID string, capabilities []string) (*Device, error) {
	if deviceID == "" || reviewerID == "" {
		return nil, errors.New("device id and reviewer id are required")
	}
	selected := normalizeCapabilities(capabilities)
	if len(selected) == 0 {
		return nil, errors.New("at least one capability must remain approved; revoke the device to disable all access")
	}

	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var device Device
	var owner sql.NullString
	var lastSeen sql.NullTime
	var requestedRaw, approvedRaw string
	err = tx.QueryRow(`SELECT id, owner_user_id, name, public_key_fingerprint, installation_id,
		platform, arch, client_version, approval_state, requested_capabilities,
		approved_capabilities, last_seen_at, created_at, updated_at
		FROM devices WHERE id = ?`, deviceID).Scan(
		&device.ID, &owner, &device.Name, &device.Fingerprint, &device.InstallationID,
		&device.Platform, &device.Arch, &device.ClientVersion, &device.ApprovalState,
		&requestedRaw, &approvedRaw, &lastSeen, &device.CreatedAt, &device.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if device.ApprovalState != EnrollmentApproved {
		return nil, fmt.Errorf("device is %s, not approved", device.ApprovalState)
	}
	requested, err := decodeCapabilities(requestedRaw)
	if err != nil {
		return nil, err
	}
	previous, err := decodeCapabilities(approvedRaw)
	if err != nil {
		return nil, err
	}
	approved := filterApprovedCapabilities(selected, requested)
	if len(approved) == 0 {
		return nil, errors.New("selected capabilities must be requested by the device")
	}
	if err := validateCapabilityDependencies(approved); err != nil {
		return nil, err
	}
	encoded, err := encodeCapabilities(approved)
	if err != nil {
		return nil, err
	}
	// Editing an approved device is an authoritative server-side decision.
	// Capabilities the Agent still declares but the administrator left unchecked
	// are denied, not converted into a new enrollment request on reconnect.
	denied := capabilitiesExcept(requested, approved)
	deniedRaw, err := encodeCapabilities(denied)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	result, err := tx.Exec(`UPDATE devices SET approved_capabilities = ?, denied_capabilities = ?, updated_at = ?
		WHERE id = ? AND approval_state = ?`, encoded, deniedRaw, now, deviceID, EnrollmentApproved)
	if err != nil {
		return nil, err
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		if err != nil {
			return nil, err
		}
		return nil, sql.ErrNoRows
	}

	// A device edit also resolves any incremental request represented by the
	// same fingerprint. If every requested capability was selected it is an
	// approval; otherwise the unchecked portion is an explicit rejection.
	var pendingID, pendingRaw string
	pendingErr := tx.QueryRow(`SELECT id, requested_capabilities FROM device_enrollment_requests
		WHERE fingerprint = ? AND state = ?`, device.Fingerprint, EnrollmentPending).Scan(&pendingID, &pendingRaw)
	switch {
	case pendingErr == nil:
		pendingCapabilities, err := decodeCapabilities(pendingRaw)
		if err != nil {
			return nil, err
		}
		nextState, rejectionReason := EnrollmentApproved, any(nil)
		if len(capabilitiesExcept(pendingCapabilities, approved)) > 0 {
			nextState = EnrollmentRejected
			rejectionReason = "capability not selected in device authorization"
		}
		if _, err := tx.Exec(`UPDATE device_enrollment_requests
			SET state = ?, reviewed_at = ?, reviewed_by = ?, rejection_reason = ?
			WHERE id = ? AND state = ?`,
			nextState, now, reviewerID, rejectionReason, pendingID, EnrollmentPending); err != nil {
			return nil, err
		}
	case !errors.Is(pendingErr, sql.ErrNoRows):
		return nil, pendingErr
	}

	if _, err := tx.Exec(`DELETE FROM device_grants WHERE device_id = ?`, deviceID); err != nil {
		return nil, err
	}
	for _, capability := range approved {
		if _, err := tx.Exec(`INSERT INTO device_grants (device_id, capability, granted_by, granted_at)
			VALUES (?, ?, ?, ?)`, deviceID, capability, reviewerID, now); err != nil {
			return nil, err
		}
	}

	// Keep the target service and public ingress lifecycle aligned with the
	// approved capabilities. Existing ingress allocations are deliberately
	// disabled when public RDP is removed; re-enabling them remains an explicit
	// administrator action.
	if slices.Contains(approved, "rdp.host") {
		var serviceID string
		serviceErr := tx.QueryRow(`SELECT id FROM rdp_services WHERE device_id = ?`, deviceID).Scan(&serviceID)
		switch {
		case errors.Is(serviceErr, sql.ErrNoRows):
			if _, err := tx.Exec(`INSERT INTO rdp_services
				(id, device_id, name, target_host, target_port, enabled, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, TRUE, ?, ?)`,
				"rdpsvc_"+uuid.NewString(), deviceID, device.Name, "127.0.0.1", 3389, now, now); err != nil {
				return nil, err
			}
		case serviceErr != nil:
			return nil, serviceErr
		default:
			if _, err := tx.Exec(`UPDATE rdp_services SET enabled = TRUE, updated_at = ? WHERE id = ?`, now, serviceID); err != nil {
				return nil, err
			}
		}
	} else {
		if _, err := tx.Exec(`UPDATE rdp_services SET enabled = FALSE, updated_at = ? WHERE device_id = ?`, now, deviceID); err != nil {
			return nil, err
		}
	}
	if !slices.Contains(approved, "rdp.host") || !slices.Contains(approved, "rdp.public") {
		if _, err := tx.Exec(`UPDATE rdp_port_allocations SET status = 'disabled', updated_at = ?
			WHERE service_id IN (SELECT id FROM rdp_services WHERE device_id = ?)`, now, deviceID); err != nil {
			return nil, err
		}
	}

	ownerID := owner.String
	// Explicit RDP grants survive unrelated capability edits. Only remove the
	// direction that became impossible when a controller/host capability is
	// revoked; new relationships must always be granted from the Server UI/API.
	if !slices.Contains(approved, "rdp.controller") {
		if _, err := tx.Exec(`DELETE FROM rdp_access_grants WHERE controller_device_id = ?`, deviceID); err != nil {
			return nil, err
		}
	}
	if !slices.Contains(approved, "rdp.host") {
		if _, err := tx.Exec(`DELETE FROM rdp_access_grants WHERE target_device_id = ?`, deviceID); err != nil {
			return nil, err
		}
	}
	if err := insertAuthorizationAudit(tx, "device.capabilities.update", reviewerID, "device", deviceID,
		map[string]any{"before": previous, "after": approved}, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	device.OwnerUserID = ownerID
	device.RequestedCapabilities = requested
	device.ApprovedCapabilities = approved
	device.DeviceMode = modeForCapabilities(approved)
	device.Enabled = true
	device.UpdatedAt = now
	if lastSeen.Valid {
		value := lastSeen.Time
		device.LastSeenAt = &value
	}
	return &device, nil
}

type sqlExecutor interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func insertAuthorizationAudit(executor sqlExecutor, action, actor, targetType, targetID string, details any, at time.Time) error {
	encoded, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = executor.Exec(`INSERT INTO authorization_audit
		(id, action, actor_user_id, target_type, target_id, details, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, "auth_"+uuid.NewString(), action, actor, targetType, targetID, string(encoded), at)
	return err
}

func filterApprovedCapabilities(selected, requested []string) []string {
	if len(selected) == 0 {
		// Least privilege: a one-click approval grants ordinary client access.
		// Extra capabilities (exit, RDP host/public ingress) must be explicit.
		selected = []string{"proxy.client"}
		if !slices.Contains(requested, "proxy.client") && len(requested) > 0 {
			selected = requested[:1]
		}
	}
	allowed := map[string]bool{
		"proxy.client": true, "proxy.exit": true, "rdp.controller": true,
		"rdp.host": true, "rdp.public": true,
		"files.client": true, "files.host": true, "pwa.messages": true,
	}
	out := make([]string, 0, len(selected))
	for _, capability := range normalizeCapabilities(selected) {
		if allowed[capability] && slices.Contains(requested, capability) {
			out = append(out, capability)
		}
	}
	return out
}

func validateCapabilityDependencies(capabilities []string) error {
	if slices.Contains(capabilities, "rdp.public") && !slices.Contains(capabilities, "rdp.host") {
		return errors.New("rdp.public requires rdp.host")
	}
	return nil
}

func fallbackDeviceName(name string) string {
	if name == "" {
		return "RelayProxy Agent"
	}
	return name
}
