package services

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker"
	"github.com/aliasproject/ingot/internal/utils"
)

// Database containers record what they are in these labels, set by
// generateComposeConfig. Docker is the only record of a configured database
// (config.Config.Databases lives in memory for one command), so every
// command reads them back through loadDatabases.
const (
	labelServiceType     = "ingot.service.type"
	labelDatabaseType    = "ingot.database.type"
	labelDatabaseVersion = "ingot.database.version"
	labelDatabasePort    = "ingot.database.port"

	serviceTypeDatabase = "database"

	// removedMarker is written to the root of a database's volume by
	// `ingot database remove`, which keeps the data. Without it, the next
	// `global start` would see a volume with no container and bring the
	// database back. `ingot database add` deletes it.
	removedMarker = ".ingot-removed"
)

// DatabaseVersions lists the versions `ingot database add` offers for each
// type, newest first. MySQL gets its long-term (LTS) releases only, not the
// quarterly ones (26.x), which lose support after about three months. 8.0
// reached end of life in April 2026 and stays for projects whose production
// still runs it. PostgreSQL 18 isn't here: its image keeps data under
// /var/lib/postgresql/18 and refuses the /var/lib/postgresql/data mount
// generateComposeConfig gives it.
var DatabaseVersions = map[string][]string{
	"mysql":      {"9.7", "8.4", "8.0"},
	"postgresql": {"17", "16", "15", "14", "13"},
}

// ParseDatabaseType turns what a user typed (mysql, postgresql, postgres,
// pgsql, any case) into a database type, or "" if it isn't one.
func ParseDatabaseType(s string) string {
	switch strings.ToLower(s) {
	case "mysql":
		return "mysql"
	case "postgresql", "postgres", "pgsql":
		return "postgresql"
	}
	return ""
}

// DatabaseDisplayName is how output names a database type.
func DatabaseDisplayName(dbType string) string {
	if dbType == "postgresql" {
		return "PostgreSQL"
	}
	return "MySQL"
}

// databaseVolume matches the volumes generateComposeConfig names
// ingot_<name>-<version> (with the namespace's prefix, config.Prefix); the
// name is the database type.
func databaseVolume() *regexp.Regexp {
	return regexp.MustCompile(`^` + regexp.QuoteMeta(config.Prefix()) + `(mysql|postgresql)-([0-9][0-9A-Za-z.]*)$`)
}

// databaseVolumeName is the volume a database's data lives in.
func databaseVolumeName(name, version string) string {
	return config.Name(fmt.Sprintf("%s-%s", name, version))
}

// databaseFromContainer reads a database's settings from its container:
// from the labels when it has them, else (a container made before the
// labels existed) from its image tag and published port. ok is false for a
// container that isn't a database.
func databaseFromContainer(info *docker.ContainerInfo) (name string, db config.DatabaseConfig, ok bool) {
	name = strings.TrimPrefix(info.Name, config.Prefix())
	if name == info.Name || name == "" {
		return "", db, false
	}

	if info.Labels[labelServiceType] == serviceTypeDatabase {
		db = config.DatabaseConfig{
			Type:    info.Labels[labelDatabaseType],
			Version: info.Labels[labelDatabaseVersion],
			Port:    info.Labels[labelDatabasePort],
		}
		if (db.Type == "mysql" || db.Type == "postgresql") && db.Version != "" && db.Port != "" {
			return name, db, true
		}
		return "", db, false
	}

	repo, tag, _ := strings.Cut(info.Image, ":")
	containerPort := ""
	switch repo {
	case "mysql":
		db.Type, containerPort = "mysql", "3306"
	case "postgres":
		db.Type, containerPort = "postgresql", "5432"
	default:
		return "", db, false
	}
	// Ingot names a database after its type, and only those were made
	// before the labels.
	if name != db.Type || tag == "" {
		return "", db, false
	}
	db.Version = tag
	for _, p := range info.Ports {
		if p.ContainerPort == containerPort && p.HostPort != "" {
			db.Port = p.HostPort
			break
		}
	}
	if db.Port == "" {
		return "", db, false
	}
	return name, db, true
}

// candidateVolumes returns the database volumes whose database has no
// container: the ones loadDatabases might start again.
func candidateVolumes(volumes []string, known map[string]config.DatabaseConfig) []string {
	var out []string
	for _, v := range volumes {
		m := databaseVolume().FindStringSubmatch(v)
		if m == nil {
			continue
		}
		if _, ok := known[m[1]]; ok {
			continue
		}
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// orphanVolumes returns, for each database name with no container, the
// version of its one volume, leaving out the volumes in skip (marked by
// `ingot database remove`). A name with volumes for more than one version
// is reported in ambiguous instead: which one to run is the user's call.
func orphanVolumes(volumes []string, known map[string]config.DatabaseConfig, skip map[string]bool) (found map[string]string, ambiguous map[string][]string) {
	byName := map[string][]string{}
	for _, v := range candidateVolumes(volumes, known) {
		if skip[v] {
			continue
		}
		m := databaseVolume().FindStringSubmatch(v)
		byName[m[1]] = append(byName[m[1]], m[2])
	}

	found = map[string]string{}
	ambiguous = map[string][]string{}
	for name, versions := range byName {
		if len(versions) == 1 {
			found[name] = versions[0]
			continue
		}
		sort.Strings(versions)
		ambiguous[name] = versions
	}
	return found, ambiguous
}

// loadDatabases fills the in-memory config with the databases Docker knows
// about, once per command:
//   - each database container, from its labels (or, for one made before
//     them, its image and port);
//   - a database volume whose container was removed, unless `ingot
//     database remove` marked it, so `global start` brings the database
//     back with its data on a free port.
//
// Databases already in the config (added by this command) are kept as they
// are. Errors are warnings: a command that doesn't need the databases
// shouldn't fail because Docker couldn't list them, and one container or
// volume that can't be read doesn't hide the others.
func (m *Manager) loadDatabases() {
	m.dbMu.Lock()
	defer m.dbMu.Unlock()
	if m.dbLoaded {
		return
	}
	m.dbLoaded = true

	warn := func(format string, args ...any) {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: "+format+"\n", args...)
	}
	known := m.config.GetDatabases()

	containers, err := m.docker.ListContainers("label=com.docker.compose.project=" + config.ComposeProject())
	if err != nil {
		warn("Couldn't read the configured databases from Docker: %v", err)
		return
	}
	for _, c := range containers {
		if c == "" {
			continue
		}
		info, err := m.docker.InspectContainer(c)
		if errors.Is(err, docker.ErrContainerNotFound) {
			continue
		}
		if err != nil {
			warn("Couldn't check whether %s is a database: %v", c, err)
			continue
		}
		name, db, ok := databaseFromContainer(info)
		if !ok {
			continue
		}
		if _, exists := known[name]; exists {
			continue
		}
		m.config.AddDatabase(name, db.Type, db.Version, db.Port)
		known[name] = db
	}

	volumes, err := m.docker.ListVolumes("name=" + config.Prefix())
	if err != nil {
		warn("Couldn't list the database volumes: %v", err)
		return
	}
	// Marked volumes are left out before the versions are counted, so a
	// removed version never makes the one in use ambiguous.
	skip := map[string]bool{}
	for _, v := range candidateVolumes(volumes, known) {
		removed, err := m.markedRemoved(v)
		if err != nil {
			warn("Couldn't check whether %s was removed, so it isn't started: %v", v, err)
			skip[v] = true
			continue
		}
		if removed {
			skip[v] = true
		}
	}
	found, ambiguous := orphanVolumes(volumes, known, skip)

	for name, versions := range ambiguous {
		names := make([]string, len(versions))
		for i, v := range versions {
			names[i] = databaseVolumeName(name, v)
		}
		warn("Found %s data for more than one version (%s) and no container, so neither is started. Run 'ingot database add' and pick the version to use, or delete the one you don't need with 'docker volume rm'.", name, strings.Join(names, ", "))
	}

	// Sorted, so ports are handed out the same way every time.
	names := make([]string, 0, len(found))
	for name := range found {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		version := found[name]
		port := m.findAvailablePort(name, known)
		m.config.AddDatabase(name, name, version, port)
		known[name] = config.DatabaseConfig{Type: name, Version: version, Port: port}
		fmt.Printf(utils.Colorize("[INFO]", utils.ColorBlue)+" Found %s data in %s with no container. 'ingot global start' runs it on port %s unless you remove it with 'ingot database remove'.\n", name, databaseVolumeName(name, version), port)
	}
}

// clearRemovedMarks deletes the removed marker from the volume of every
// configured database, so a database Ingot runs is always one the next
// start would bring back. A database added again after `ingot database
// remove`, by `database add` or the installer, uses its old data.
func (m *Manager) clearRemovedMarks() error {
	databases := m.config.GetDatabases()
	for _, name := range sortedDatabaseNames(databases) {
		volume := databaseVolumeName(name, databases[name].Version)
		if !m.docker.VolumeExists(volume) {
			continue
		}
		if err := m.docker.RemoveFileFromVolume(volume, removedMarker); err != nil {
			return fmt.Errorf("failed to clear the removed mark on %s: %w", volume, err)
		}
	}
	return nil
}

// markedRemoved reports whether `ingot database remove` marked the volume.
func (m *Manager) markedRemoved(volume string) (bool, error) {
	_, err := m.docker.ReadFileFromVolume(volume, removedMarker)
	if errors.Is(err, docker.ErrFileNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// sortedDatabaseNames returns the names in databases in a fixed order, so
// the compose config and listings don't change between runs.
func sortedDatabaseNames(databases map[string]config.DatabaseConfig) []string {
	names := make([]string, 0, len(databases))
	for name := range databases {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
