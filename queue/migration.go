package queue

import (
	"fmt"

	"github.com/AlexGalhardo/vukem/schema"
)

// MigrationID is the id of the migration Migrations returns; it names the
// framework's own migration in vukem migrate:status.
const MigrationID = "20261018000000_vukem_create_queue_tables"

// MetaMigrationID is the id of the migration that adds the meta column of
// propagated values (see [Propagator]).
const MetaMigrationID = "20261228000000_vukem_add_queue_meta"

// Migrations returns the migrations that create the queue tables named by
// o and add what later releases need, so an app can manage them with vukem migrate instead of leaving them
// to the boot-time CreateTables:
//
//	vukem.WithMigrations(slices.Concat(
//		stores.Migrations(stores.Options{}),
//		migrations.All(),
//	))
//
// The migrations run the same statements as CreateTables, which stays as
// the fallback for apps that do not register them. On a database where the
// tables or columns already exist (the driver created them before the app
// opted in) a migration records itself and changes nothing, so an upgrade
// never fails on a conflicting statement; rolling back the first drops both
// tables.
func Migrations(o DatabaseOptions) []schema.Migration {
	jobs, failed, batches := tableNames(o)

	return []schema.Migration{{
		ID:       MigrationID,
		AnyOrder: true,
		Up: func(s *schema.Schema) error {
			if err := checkTables(jobs, failed); err != nil {
				return err
			}

			has, err := s.HasTable(jobs)
			if err != nil {
				return fmt.Errorf("queue: look for table %s: %w", jobs, err)
			}

			if has {
				return nil
			}

			for _, stmt := range tableDDL(s.SQLDialect(), jobs, failed) {
				if err := s.Raw(stmt); err != nil {
					return err
				}
			}

			return nil
		},
		Down: func(s *schema.Schema) error {
			if err := checkTables(jobs, failed); err != nil {
				return err
			}

			if err := s.DropIfExists(failed); err != nil {
				return err
			}

			return s.DropIfExists(jobs)
		},
	}, metaMigration(jobs, failed), batchMigration(batches)}
}

// batchMigration creates the job batches table when missing.
func batchMigration(batches string) schema.Migration {
	return schema.Migration{
		ID:       BatchMigrationID,
		AnyOrder: true,
		Up: func(s *schema.Schema) error {
			if err := checkTables(batches); err != nil {
				return err
			}

			has, err := s.HasTable(batches)
			if err != nil {
				return fmt.Errorf("queue: look for table %s: %w", batches, err)
			}

			if has {
				return nil
			}

			for _, stmt := range batchTableDDL(s.SQLDialect(), batches) {
				if err := s.Raw(stmt); err != nil {
					return err
				}
			}

			return nil
		},
		Down: func(s *schema.Schema) error {
			if err := checkTables(batches); err != nil {
				return err
			}

			return s.DropIfExists(batches)
		},
	}
}

// metaMigration adds the meta column to the tables that miss it.
func metaMigration(jobs, failed string) schema.Migration {
	each := func(s *schema.Schema, present bool, stmt string) error {
		if err := checkTables(jobs, failed); err != nil {
			return err
		}

		for _, table := range []string{jobs, failed} {
			has, err := s.HasColumn(table, "meta")
			if err != nil {
				return fmt.Errorf("queue: look for the meta column of %s: %w", table, err)
			}

			// HasColumn is false while recording, which has to list the statements.
			if has != present && !s.Recording() {
				continue
			}

			if err := s.Raw(render(s.SQLDialect(), table, table, stmt)); err != nil {
				return err
			}
		}

		return nil
	}

	return schema.Migration{
		ID:       MetaMigrationID,
		AnyOrder: true,
		Up: func(s *schema.Schema) error {
			return each(s, false, `ALTER TABLE {j} ADD COLUMN `+metaColumn)
		},
		Down: func(s *schema.Schema) error {
			return each(s, true, `ALTER TABLE {j} DROP COLUMN meta`)
		},
	}
}
