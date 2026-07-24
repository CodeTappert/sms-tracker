package main

import (
	"bytes"
	"encoding/binary"
)

// --- Randomizer block auto-locator (string anchor + structural signature) ---
//
// The randomizer injects an ability block into GameCube RAM:
//
//	[ seed u32 @ skills-0x1D ] ... [ skills: 23 x (0/1) ] [ shine map: 23 x u32 ]
//
// Its base moves between randomizer versions, so we find it at runtime in two
// steps, with no hardcoded address on the happy path:
//
//  1. ANCHOR: locate a constant rodata string the randomizer always ships (its
//     info-panel format strings). This confirms the mod is loaded and tells us
//     roughly where its module sits. Cached once found.
//  2. STRUCTURE: within a window around the anchor, find the skills array (23x
//     0/1, >=1 unlocked) immediately followed by a valid shine map (23 valid
//     shine IDs, >=15 distinct, and at least one "no shine" sentinel). The
//     sentinel requirement is what rejects coincidental small-int tables; the
//     validity of the whole thing means we only lock on once a save is loaded.

// anchorStrings are constant across seeds (and, very likely, across versions).
var anchorStrings = [][]byte{
	[]byte("startWithAllUnlocks"),
	[]byte("SEED: %08lX"),
	[]byte("UNLOCKED (%d/%d)"),
	[]byte("SAVE SETTINGS"),
}

const (
	maxRealShineID = 119        // SMS has 120 shines (0..119)
	shineSentinelA = 9999       // "no shine" sentinels the randomizer may store
	shineSentinelB = 0xFFFFFFFF //
	minDistinctIDs = 15         // a real shine map has ~22 distinct real IDs
	skillsLen      = 23         // number of abilities (matches skillNames)

	ramStart  = 0x80000000
	ramEnd    = 0x81800000
	ramBlock  = 0x400000 // scan granularity (4 MB)
	numBlocks = 6        // 24 MB main RAM

	// The data block and the format strings live in the same loaded module, a
	// few KB apart; search this far either side of the anchor string.
	blockSearchRadius = 0x40000 // +/-256 KB

	// Last-resort address for randomizer v0.3.6, used only if no anchor string
	// is found (e.g. a future version renamed all of them).
	fallbackSkillsAddr = 0x8044A431
)

func isValidShineID(v uint32) bool {
	return v <= maxRealShineID || v == shineSentinelA || v == shineSentinelB
}

func looksLikeSkills(s []byte) bool {
	if len(s) != skillsLen {
		return false
	}
	for _, b := range s {
		if b > 1 {
			return false
		}
	}
	return true
}

func looksLikeShineMap(m []byte) bool {
	if len(m) < skillsLen*4 {
		return false
	}
	distinct, sentinels := 0, 0
	var seen [maxRealShineID + 1]bool
	for k := 0; k < skillsLen; k++ {
		v := binary.BigEndian.Uint32(m[k*4:])
		switch {
		case v <= maxRealShineID:
			if !seen[v] {
				seen[v] = true
				distinct++
			}
		case v == shineSentinelA || v == shineSentinelB:
			sentinels++
		default:
			return false
		}
	}
	return distinct >= minDistinctIDs && sentinels >= 1
}

// findAnchor scans RAM for any known randomizer string and returns its address.
func (d *DolphinHookManager) findAnchor() (uint32, bool) {
	for blk := 0; blk < numBlocks; blk++ {
		base := uint32(ramStart) + uint32(blk*ramBlock)
		data, err := d.Read(base, ramBlock)
		if err != nil || data == nil {
			continue
		}
		for _, s := range anchorStrings {
			if idx := bytes.Index(data, s); idx >= 0 {
				return base + uint32(idx), true
			}
		}
	}
	return 0, false
}

// scanForBlock returns the skills-array address of the best structural match in
// data (whose first byte is at base), or ok=false if none qualifies.
func scanForBlock(data []byte, base uint32) (uint32, bool) {
	const shineBytes = skillsLen * 4
	bestScore := -1
	var best uint32

	limit := len(data) - skillsLen - shineBytes
	for i := 0; i <= limit; i++ {
		if data[i] > 1 {
			continue
		}
		// Skills array: 23 bytes of 0/1, at least one unlocked.
		ones, ok := 0, true
		for k := 0; k < skillsLen; k++ {
			b := data[i+k]
			if b > 1 {
				ok = false
				break
			}
			if b == 1 {
				ones++
			}
		}
		if !ok || ones == 0 {
			continue
		}

		// Shine map immediately after: valid IDs, distinct, with a sentinel.
		mapOff := i + skillsLen
		distinct, sentinels := 0, 0
		var seen [maxRealShineID + 1]bool
		for k := 0; k < skillsLen; k++ {
			v := binary.BigEndian.Uint32(data[mapOff+k*4:])
			switch {
			case v <= maxRealShineID:
				if !seen[v] {
					seen[v] = true
					distinct++
				}
			case v == shineSentinelA || v == shineSentinelB:
				sentinels++
			default:
				ok = false
			}
			if !ok {
				break
			}
		}
		if !ok || distinct < minDistinctIDs || sentinels == 0 {
			continue
		}

		if score := distinct + ones + sentinels*5; score > bestScore {
			bestScore = score
			best = base + uint32(i)
		}
	}
	if bestScore < 0 {
		return 0, false
	}
	return best, true
}

// findBlockNear scans a window around the anchor for the data block.
func (d *DolphinHookManager) findBlockNear(anchor uint32) (uint32, bool) {
	start := uint32(ramStart)
	if anchor > uint32(ramStart)+blockSearchRadius {
		start = anchor - blockSearchRadius
	}
	end := anchor + blockSearchRadius
	if end > uint32(ramEnd) {
		end = uint32(ramEnd)
	}
	data, err := d.Read(start, int(end-start))
	if err != nil || data == nil {
		return 0, false
	}
	return scanForBlock(data, start)
}

// LocateRandomizerBlock finds the ability block and sets the addresses. Until a
// save is loaded (structure valid) it leaves BlockFound false and retries.
func (d *DolphinHookManager) LocateRandomizerBlock() bool {
	// 1. Anchor on a randomizer string (cached across attempts).
	if d.ModuleAnchor == 0 {
		if a, ok := d.findAnchor(); ok {
			d.ModuleAnchor = a
		}
	}

	// 2. Structural search around the anchor.
	if d.ModuleAnchor != 0 {
		if skills, ok := d.findBlockNear(d.ModuleAnchor); ok {
			d.setBlock(skills, "auto")
			return true
		}
	}

	// 3. Fallback: the known v0.3.6 address, still validity-gated.
	if s, err := d.Read(fallbackSkillsAddr, skillsLen); err == nil && looksLikeSkills(s) {
		if m, err := d.Read(fallbackSkillsAddr+OFF_SKILLS_TO_SHINES, skillsLen*4); err == nil && looksLikeShineMap(m) {
			d.setBlock(fallbackSkillsAddr, "fallback")
			return true
		}
	}

	d.BlockFound = false
	return false
}

func (d *DolphinHookManager) setBlock(skills uint32, how string) {
	d.SkillsAddr = skills
	d.ShinesAddr = skills + OFF_SKILLS_TO_SHINES
	d.SeedAddr = skills - OFF_SEED_TO_SKILLS
	d.BlockFound = true
	// Drop any skills snapshot from a previous (possibly different) block so the
	// next read establishes a fresh baseline instead of diffing across blocks
	// (which would spam phantom "skill changed" events).
	d.LastSkills = nil
	d.ShineIDs = nil
	debugf("Randomizer block located (%s): skills=0x%08X, shine map=0x%08X, seed=0x%08X.\n",
		how, d.SkillsAddr, d.ShinesAddr, d.SeedAddr)
}
