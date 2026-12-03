package domain

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gameap/gameap/pkg/idgen"
	"github.com/google/uuid"
	"github.com/rs/xid"
)

type ServerInstalledStatus int

const (
	ServerInstalledStatusNotInstalled       ServerInstalledStatus = 0
	ServerInstalledStatusInstalled          ServerInstalledStatus = 1
	ServerInstalledStatusInstallationInProg ServerInstalledStatus = 2
)

func (s ServerInstalledStatus) Valid() bool {
	switch s {
	case ServerInstalledStatusNotInstalled,
		ServerInstalledStatusInstalled,
		ServerInstalledStatusInstallationInProg:
		return true
	default:
		return false
	}
}

type Server struct {
	ID               uint                  `db:"id"`
	UID              uuid.UUID             `db:"uid"`
	UUID             uuid.UUID             `db:"-"`
	UUIDShort        string                `db:"-"`
	Enabled          bool                  `db:"enabled"`
	Installed        ServerInstalledStatus `db:"installed"`
	Blocked          bool                  `db:"blocked"`
	Name             string                `db:"name"`
	GameID           string                `db:"game_id"`
	DSID             uint                  `db:"ds_id"`
	GameModID        uint                  `db:"game_mod_id"`
	Expires          *time.Time            `db:"expires"`
	ServerIP         string                `db:"server_ip"`
	ServerPort       int                   `db:"server_port"`
	QueryPort        *int                  `db:"query_port"`
	RconPort         *int                  `db:"rcon_port"`
	Rcon             *string               `db:"rcon"`
	Dir              string                `db:"dir"`
	SuUser           *string               `db:"su_user"`
	CPULimit         *int                  `db:"cpu_limit"`
	RAMLimit         *int                  `db:"ram_limit"`
	NetLimit         *int                  `db:"net_limit"`
	StartCommand     *string               `db:"start_command"`
	StopCommand      *string               `db:"stop_command"`
	ForceStopCommand *string               `db:"force_stop_command"`
	RestartCommand   *string               `db:"restart_command"`
	ProcessActive    bool                  `db:"process_active"`
	LastProcessCheck *time.Time            `db:"last_process_check"`
	Vars             ServerVars            `db:"vars"`
	Metadata         Metadata              `db:"metadata"`
	CreatedAt        *time.Time            `db:"created_at"`
	UpdatedAt        *time.Time            `db:"updated_at"`
	DeletedAt        *time.Time            `db:"deleted_at"`
}

const timeExpireProcessCheck = 2 * time.Minute

// IsOnline returns true when the daemon's last process check was recent and the process was active.
// The IsZero check is a defensive fast-path; without it, the After() comparison would still yield
// false for a zero-value time, so equivalent behavior — kept for clarity.
func (s *Server) IsOnline() bool {
	if s.LastProcessCheck == nil || s.LastProcessCheck.IsZero() {
		return false
	}

	return s.ProcessActive && s.LastProcessCheck.UTC().After(time.Now().UTC().Add(-timeExpireProcessCheck))
}

func (s *Server) Hydrate() {
	s.UUID = s.UID
	s.UUIDShort = s.UID.String()[:8]
}

func (s *Server) XID() xid.ID {
	return idgen.UUIDToXID(s.UID)
}

// RconPassword returns the configured RCON password, or an empty string when the server has none.
func (s *Server) RconPassword() string {
	if s.Rcon == nil {
		return ""
	}

	return *s.Rcon
}

// Ports returns the ports the server occupies on its address: the server port
// plus the query and RCON ports when they are set, each listed once.
func (s *Server) Ports() []int {
	ports := []int{s.ServerPort}

	for _, port := range []*int{s.QueryPort, s.RconPort} {
		if port != nil && !slices.Contains(ports, *port) {
			ports = append(ports, *port)
		}
	}

	return ports
}

// StartCommandUses reports whether the start command passes the {shortcode}
// placeholder, in either letter case ReplaceServerShortcodes substitutes.
func (s *Server) StartCommandUses(shortcode string) bool {
	if s.StartCommand == nil {
		return false
	}

	return strings.Contains(*s.StartCommand, "{"+strings.ToLower(shortcode)+"}") ||
		strings.Contains(*s.StartCommand, "{"+strings.ToUpper(shortcode)+"}")
}

// ReplaceServerShortcodes replaces shortcode placeholders in a command string with server-specific values.
// It first replaces any extra data provided, then replaces standard server shortcodes.
// Shortcodes are replaced in the format {key} with their corresponding values.
func (s *Server) ReplaceServerShortcodes(node *Node, command string, extra map[string]string) string {
	// Replace extra data first
	for key, value := range extra {
		command = strings.ReplaceAll(command, "{"+key+"}", value)
	}

	// Build the replacement map for server shortcodes
	replaceMap := map[string]string{
		"node_work_path": node.WorkPath,
		// The daemon's default tools_path. A daemon with another tools_path
		// keeps its tools there, and one that runs as root on Linux or macOS
		// keeps them outside work_path, in <state_path>/tools by default, and
		// runs <work_path>/tools/<name> as root only where that file and every
		// directory above it are root's alone. The daemon runs the node's
		// console scripts as it gets them, so leaving this to it needs daemons
		// that expand it there and a panel that knows which daemons do.
		"node_tools_path": node.WorkPath + "/tools",
		"host":            s.ServerIP,
		"port":            strconv.Itoa(s.ServerPort),
		"query_port":      "", // default empty, may be set below
		"rcon_port":       "", // default empty, may be set below
		"user":            "", // default empty, may be set below
		"id":              strconv.FormatUint(uint64(s.ID), 10),
		"uuid":            s.UUID.String(),
		"uuid_short":      s.UUIDShort,
		"game":            s.GameID,
		"dir":             s.Dir,
	}

	// Add optional fields if they are set
	if s.QueryPort != nil {
		replaceMap["query_port"] = strconv.Itoa(*s.QueryPort)
	}

	if s.RconPort != nil {
		replaceMap["rcon_port"] = strconv.Itoa(*s.RconPort)
	}

	if s.SuUser != nil {
		replaceMap["user"] = *s.SuUser
	}

	// Replace all server shortcodes. Keys in replaceMap are stored lowercase ASCII;
	// the ToLower line is defensive against future case changes, the ToUpper line allows
	// callers to use {HOST}, {PORT}, etc. in commands.
	for key, value := range replaceMap {
		command = strings.ReplaceAll(command, "{"+key+"}", value)
		command = strings.ReplaceAll(command, "{"+strings.ToLower(key)+"}", value)
		command = strings.ReplaceAll(command, "{"+strings.ToUpper(key)+"}", value)
	}

	return command
}
