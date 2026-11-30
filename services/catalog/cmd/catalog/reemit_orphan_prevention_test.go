package main

import (
	"testing"

	"github.com/google/uuid"

	"ticketing/services/catalog/internal/store"
)

// enabledSeatedRow is the orphan correction's candidate row: a slot bound to a
// rule-enabled seat-map version.
func enabledSeatedRow() store.Performance {
	p := perfRow("single")
	mapID := uuid.New()
	p.SeatMapID = &mapID
	p.OrphanPreventionEnabled = true
	return p
}

// TKT-617: the orphan correction runner, against the same contract.
func TestReemitOrphanPreventionRunner(t *testing.T) { testReemitRunner(t, orphanCommand) }
