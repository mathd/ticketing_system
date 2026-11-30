package main

import (
	"testing"

	"github.com/google/uuid"

	"ticketing/services/catalog/internal/store"
)

// ruleOffSeatedRow is the ordering correction's candidate row: a slot bound to
// a seat-map version with the orphan rule off.
func ruleOffSeatedRow() store.Performance {
	p := perfRow("single")
	mapID := uuid.New()
	p.SeatMapID = &mapID
	return p
}

// TKT-617: the ordering correction runner, against the same contract.
func TestReemitBestAvailableOrderingRunner(t *testing.T) { testReemitRunner(t, orderingCommand) }
