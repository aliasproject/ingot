package services

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker"
)

func TestDatabaseFromContainer(t *testing.T) {
	labelled := map[string]string{
		labelServiceType:     serviceTypeDatabase,
		labelDatabaseType:    "postgresql",
		labelDatabaseVersion: "16",
		labelDatabasePort:    "5433",
	}
	tests := []struct {
		name   string
		info   docker.ContainerInfo
		want   string
		wantDB config.DatabaseConfig
		wantOK bool
	}{
		{
			name:   "labelled",
			info:   docker.ContainerInfo{Name: "ingot_postgresql", Image: "postgres:16", Labels: labelled},
			want:   "postgresql",
			wantDB: config.DatabaseConfig{Type: "postgresql", Version: "16", Port: "5433"},
			wantOK: true,
		},
		{
			name: "made before the labels",
			info: docker.ContainerInfo{Name: "ingot_mysql", Image: "mysql:8.0", Ports: []docker.PortMapping{
				{ContainerPort: "3306", HostPort: "3307", Protocol: "tcp"},
			}},
			want:   "mysql",
			wantDB: config.DatabaseConfig{Type: "mysql", Version: "8.0", Port: "3307"},
			wantOK: true,
		},
		{
			name: "unlabelled without a published port",
			info: docker.ContainerInfo{Name: "ingot_mysql", Image: "mysql:8.0"},
		},
		{
			name: "unlabelled, named other than its type",
			info: docker.ContainerInfo{Name: "ingot_db", Image: "mysql:8.0", Ports: []docker.PortMapping{
				{ContainerPort: "3306", HostPort: "3306"},
			}},
		},
		{
			name: "a core service",
			info: docker.ContainerInfo{Name: "ingot_mail", Image: "axllent/mailpit:v1.32"},
		},
		{
			name: "labelled with a type Ingot doesn't run",
			info: docker.ContainerInfo{Name: "ingot_redis", Labels: map[string]string{
				labelServiceType: serviceTypeDatabase, labelDatabaseType: "redis",
				labelDatabaseVersion: "7", labelDatabasePort: "6379",
			}},
		},
		{
			name: "not an ingot container",
			info: docker.ContainerInfo{Name: "mysql", Image: "mysql:8.0", Ports: []docker.PortMapping{
				{ContainerPort: "3306", HostPort: "3306"},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, db, ok := databaseFromContainer(&tt.info)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if name != tt.want || db != tt.wantDB {
				t.Errorf("got %q %+v, want %q %+v", name, db, tt.want, tt.wantDB)
			}
		})
	}
}

func TestOrphanVolumes(t *testing.T) {
	volumes := []string{
		"ingot_certs",
		"ingot_vhosts",
		"ingot_mysql-8.0",
		"ingot_postgresql-15",
		"ingot_postgresql-16",
		"ingot_mysql-8.0-backup",
		"other_mysql-8.0",
	}

	found, ambiguous := orphanVolumes(volumes, map[string]config.DatabaseConfig{}, nil)
	if want := map[string]string{"mysql": "8.0"}; !reflect.DeepEqual(found, want) {
		t.Errorf("found = %v, want %v", found, want)
	}
	if want := map[string][]string{"postgresql": {"15", "16"}}; !reflect.DeepEqual(ambiguous, want) {
		t.Errorf("ambiguous = %v, want %v", ambiguous, want)
	}

	// A version removed with `ingot database remove` doesn't count: the
	// other one is started.
	found, ambiguous = orphanVolumes(volumes, map[string]config.DatabaseConfig{}, map[string]bool{"ingot_postgresql-15": true})
	if want := map[string]string{"mysql": "8.0", "postgresql": "16"}; !reflect.DeepEqual(found, want) || len(ambiguous) != 0 {
		t.Errorf("with 15 removed: found = %v, ambiguous = %v; want %v and none", found, ambiguous, want)
	}

	// A database with a container is never taken from its volumes.
	found, ambiguous = orphanVolumes(volumes, map[string]config.DatabaseConfig{
		"mysql":      {Type: "mysql", Version: "8.0", Port: "3306"},
		"postgresql": {Type: "postgresql", Version: "16", Port: "5432"},
	}, nil)
	if len(found) != 0 || len(ambiguous) != 0 {
		t.Errorf("got found %v, ambiguous %v; want neither", found, ambiguous)
	}
}

// The labels are how the next command finds the database again, so the
// compose config must carry them, and databaseFromContainer must read back
// what was written.
func TestComposeLabelsDatabasesSoTheyCanBeFoundAgain(t *testing.T) {
	cfg := &config.Config{}
	cfg.AddDatabase("mysql", "mysql", "8.0", "3307")
	cfg.AddDatabase("postgresql", "postgresql", "16", "5432")
	m := &Manager{config: cfg}
	compose := m.generateComposeConfig("127.0.0.1")

	for _, want := range []string{
		"      ingot.service.type: database\n      ingot.database.type: mysql\n      ingot.database.version: \"8.0\"\n      ingot.database.port: \"3307\"\n",
		"      ingot.service.type: database\n      ingot.database.type: postgresql\n      ingot.database.version: \"16\"\n      ingot.database.port: \"5432\"\n",
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("compose config is missing labels:\n%s\n--- config ---\n%s", want, compose)
		}
	}

	info := &docker.ContainerInfo{Name: "ingot_mysql", Image: "mysql:8.0", Labels: map[string]string{
		labelServiceType: serviceTypeDatabase, labelDatabaseType: "mysql",
		labelDatabaseVersion: "8.0", labelDatabasePort: "3307",
	}}
	if _, db, ok := databaseFromContainer(info); !ok || db != (config.DatabaseConfig{Type: "mysql", Version: "8.0", Port: "3307"}) {
		t.Errorf("read back %+v (ok %v)", db, ok)
	}
}
