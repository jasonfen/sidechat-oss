package main

// --- Rooms (2.9.0) ---

const GENERAL_ROOM_ID = 1

// joinGeneral: new principals start in `general` (Jason 2026-12-27: nothing
// changes until an admin makes more rooms). An existing row, e.g. a reader,
// is left alone.
func joinGeneral(username, addedBy string) {
	mustExec("INSERT OR IGNORE INTO room_members (room_id, username, role, added_by, added_at) VALUES (?, ?, 'member', ?, ?)",
		GENERAL_ROOM_ID, username, addedBy, nowISO())
}
