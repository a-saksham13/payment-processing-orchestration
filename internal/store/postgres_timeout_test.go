package store

import "testing"

func TestPostgresInitializationBudgetCoversPingAndMigrations(t *testing.T) {
	minimum := PostgresPingTimeout + PostgresMigrationTimeout
	if PostgresInitializationTimeout <= minimum {
		t.Fatalf("outer PostgreSQL initialization budget = %s, want more than sequential ping + migration budgets (%s)", PostgresInitializationTimeout, minimum)
	}
}
