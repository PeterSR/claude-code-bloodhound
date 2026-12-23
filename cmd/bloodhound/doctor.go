package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/PeterSR/claude-code-bloodhound/internal/account"
	"github.com/PeterSR/claude-code-bloodhound/internal/api/routes"
	"github.com/PeterSR/claude-code-bloodhound/internal/config"
	"github.com/PeterSR/claude-code-bloodhound/internal/projectconfig"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
	"github.com/PeterSR/claude-code-bloodhound/internal/usage"
	"github.com/PeterSR/claude-code-bloodhound/internal/version"
)

var (
	doctorJSON        bool
	doctorProjectsDir string
)

// doctorReport is the --json shape of `bloodhound doctor`. Built alongside
// the human-readable sections in RunE below (same values, same order) so
// the two can't drift into reporting different things; see the io.Discard
// trick at the top of RunE for how that's kept to one code path.
type doctorReport struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
	GoOS      string `json:"go_os"`
	GoArch    string `json:"go_arch"`
	GoVersion string `json:"go_version"`

	Paths struct {
		DataDir             string `json:"data_dir"`
		StateDir            string `json:"state_dir"`
		ConfigDir           string `json:"config_dir"`
		ConfigFile          string `json:"config_file"`
		ClaudeProjectsDir   string `json:"claude_projects_dir"`
		ClaudeProjectsFound bool   `json:"claude_projects_found"`
	} `json:"paths"`

	Config    *config.Config `json:"config,omitempty"`
	APISocket string         `json:"api_socket,omitempty"`

	// ProjectConfig is what the working directory doctor was run from says
	// about bloodhound's behaviour toward its sessions. A separate schema
	// from Config rather than an overlay on it. See internal/projectconfig.
	ProjectConfig *projectConfigReport `json:"project_config,omitempty"`

	ClaudeBinaryPath  string `json:"claude_binary_path,omitempty"`
	ClaudeBinaryState string `json:"claude_binary_state,omitempty"`

	Database struct {
		Path          string `json:"path"`
		SchemaVersion int    `json:"schema_version"`
		DeviceID      string `json:"device_id"`
	} `json:"database"`

	// Accounts is every Claude account seen, and ClaudeDirs is what each
	// watched config dir is logged in to right now, per its state file.
	Accounts   []store.Account   `json:"accounts,omitempty"`
	ClaudeDirs []doctorClaudeDir `json:"claude_dirs,omitempty"`

	Extractor          *usage.Extractor `json:"extractor,omitempty"`
	ExtractorOrigin    string           `json:"extractor_origin,omitempty"`
	ExtractorStatePath string           `json:"extractor_state_path,omitempty"`
	ExtractorSnapshot  string           `json:"extractor_snapshot_path,omitempty"`

	// Coverage is the on-disk-vs-ingested tally per transcript shape (see
	// internal/store/coverage_ops.go). Always populated when the database
	// opened successfully; doctor.go only calls CheckCoverage and prints
	// the result, all the counting logic lives in store.
	Coverage store.CoverageReport `json:"coverage"`

	// HistoryRepair is a dry run of `repair --dedupe-history` at the
	// default window and default (not --all) scope. Nil only when the
	// dry run itself failed. Coverage answers "is anything missing";
	// this answers the other half, "is anything counted twice" — the
	// state an upgrader lands in when their history predates the
	// ingester fix.
	HistoryRepair *store.RepairStats `json:"history_repair,omitempty"`

	// Errors collects anything that went wrong gathering the above without
	// aborting the rest of the report (mirrors the human output's inline
	// "ERROR" annotations, just collected in one place for --json).
	Errors []string `json:"errors,omitempty"`
}

// doctorClaudeDir is one watched config dir as doctor sees it.
type doctorClaudeDir struct {
	Dir         string `json:"dir"`
	StateFile   string `json:"state_file"`
	AccountUUID string `json:"account_uuid,omitempty"`
	OrgUUID     string `json:"org_uuid,omitempty"`
	OAuth       bool   `json:"oauth"`
	// AccountID is the dir's newest recorded login, 0 before the first
	// ingest or poll has observed it.
	AccountID int64  `json:"account_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

// projectConfigReport is the doctor view of the nearest .bloodhound file:
// where it was found, what it resolved to, and anything in it this build did
// not recognise.
type projectConfigReport struct {
	Cwd         string               `json:"cwd"`
	Path        string               `json:"path,omitempty"`
	Config      projectconfig.Config `json:"config"`
	UnknownKeys []string             `json:"unknown_keys,omitempty"`
	Problems    []string             `json:"problems,omitempty"`
}

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Print build info, paths, config status, DB schema version, and transcript coverage",
	RunE: func(cmd *cobra.Command, args []string) error {
		realOut := cmd.OutOrStdout()
		// Human text is printed unconditionally below via w, same as
		// before this command had a --json mode; when --json is set, w
		// writes to io.Discard so none of it reaches the terminal, and
		// the doctorReport gathered alongside is marshalled instead. This
		// keeps one code path building the data (no separate JSON-only
		// branch to fall out of sync with the printed one).
		w := realOut
		if doctorJSON {
			w = io.Discard
		}

		var rep doctorReport
		rep.Version, rep.Commit, rep.BuildDate = version.Version, version.Commit, version.Date
		rep.GoOS, rep.GoArch, rep.GoVersion = runtime.GOOS, runtime.GOARCH, runtime.Version()

		fmt.Fprintf(w, "bloodhound %s (commit %s, built %s)\n", version.Version, version.Commit, version.Date)
		fmt.Fprintf(w, "go runtime: %s/%s (%s)\n", runtime.GOOS, runtime.GOARCH, runtime.Version())

		fmt.Fprintln(w, "\nPaths:")
		dataDir, err := config.DataDir()
		rep.Paths.DataDir = dataDir
		fmt.Fprintf(w, "  data dir:    %s%s\n", dataDir, errSuffix(err))
		stateDir, err := config.StateDir()
		rep.Paths.StateDir = stateDir
		fmt.Fprintf(w, "  state dir:   %s%s\n", stateDir, errSuffix(err))
		cfgDir, err := config.ConfigDir()
		rep.Paths.ConfigDir = cfgDir
		fmt.Fprintf(w, "  config dir:  %s%s\n", cfgDir, errSuffix(err))
		cfgPath, err := config.Path()
		rep.Paths.ConfigFile = cfgPath
		fmt.Fprintf(w, "  config file: %s%s\n", cfgPath, errSuffix(err))
		projects, err := config.ClaudeProjectsDirs()
		rep.Paths.ClaudeProjectsDir = strings.Join(projects, ", ")
		rep.Paths.ClaudeProjectsFound = len(projects) > 0
		for _, p := range projects {
			state := "found"
			if !dirExists(p) {
				state = "missing"
				rep.Paths.ClaudeProjectsFound = false
			}
			fmt.Fprintf(w, "  claude projects: %s (%s)\n", p, state)
		}
		if err != nil {
			fmt.Fprintf(w, "  claude projects: %s\n", errSuffix(err))
		}

		fmt.Fprintln(w, "\nConfig:")
		cfg, err := config.Load()
		if err != nil {
			fmt.Fprintf(w, "  load: ERROR: %v\n", err)
			rep.Errors = append(rep.Errors, fmt.Sprintf("config load: %v", err))
		} else {
			rep.Config = &cfg
			sockPath, sockErr := routes.SocketPath()
			rep.APISocket = sockPath
			fmt.Fprintf(w, "  api socket:       %s%s\n", sockPath, errSuffix(sockErr))
			fmt.Fprintf(w, "  poll interval:    %ds\n", cfg.PollIntervalS)
			fmt.Fprintf(w, "  ingest interval:  %ds\n", cfg.IngestIntervalS)
			fmt.Fprintf(w, "  aggregate intvl:  %ds\n", cfg.AggregateIntervalS)
			fmt.Fprintf(w, "  plan tier:        %s (cosmetic)\n", cfg.PlanTier)
			fmt.Fprintf(w, "  join the pack:    %v\n", cfg.JoinThePack)
			binPath, binState := claudeBinaryStatus(cfg.ClaudeBinary)
			rep.ClaudeBinaryPath, rep.ClaudeBinaryState = binPath, binState
			fmt.Fprintf(w, "  claude binary:    %s (%s)\n", binPath, binState)
		}

		fmt.Fprintln(w, "\nProject config (for the current directory):")
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(w, "  cwd: ERROR: %v\n", err)
			rep.Errors = append(rep.Errors, fmt.Sprintf("cwd: %v", err))
		} else {
			pcfg, found, perr := projectconfig.Load(cwd)
			pr := &projectConfigReport{Cwd: cwd, Path: found.Path, Config: pcfg,
				UnknownKeys: found.UnknownKeys, Problems: found.Problems}
			rep.ProjectConfig = pr
			fmt.Fprintf(w, "  cwd:              %s\n", cwd)
			switch {
			case perr != nil:
				fmt.Fprintf(w, "  file: ERROR: %v\n", perr)
				rep.Errors = append(rep.Errors, fmt.Sprintf("project config: %v", perr))
			case found.Path == "":
				fmt.Fprintf(w, "  file:             none (defaults apply)\n")
			default:
				fmt.Fprintf(w, "  file:             %s\n", found.Path)
			}
			fmt.Fprintf(w, "  pressure:         %s\n", describePressure(pcfg.Pressure))
			fmt.Fprintf(w, "  writeup nudge:    %s\n", describeNudge(pcfg.WriteupNudge))
			fmt.Fprintf(w, "  cache nudge:      %s\n", describeNudge(pcfg.CacheNudge))
			fmt.Fprintf(w, "  wakeup:           %s\n", describeWakeup(pcfg.Wakeup))
			for _, prob := range found.Problems {
				// A value this build understands the name of and cannot use.
				// Reported as an error rather than a note: the file asked for
				// something specific and is silently not getting it.
				fmt.Fprintf(w, "  problem:          %s\n", prob)
				rep.Errors = append(rep.Errors, fmt.Sprintf("project config: %s", prob))
			}
			if len(found.UnknownKeys) > 0 {
				// Named rather than ignored: the project schema is disjoint
				// from the global one, so a global key put in here parses,
				// does nothing, and would otherwise say nothing either.
				fmt.Fprintf(w, "  unknown keys:     %s (ignored)\n", strings.Join(found.UnknownKeys, ", "))
			}
		}

		fmt.Fprintln(w, "\nDatabase:")
		ctx := context.Background()
		s, err := store.Open(ctx)
		if err != nil {
			fmt.Fprintf(w, "  open: ERROR: %v\n", err)
			rep.Errors = append(rep.Errors, fmt.Sprintf("db open: %v", err))
			if doctorJSON {
				printDoctorJSON(realOut, rep)
			}
			return err
		}
		defer s.Close()
		rep.Database.Path = s.Path
		fmt.Fprintf(w, "  path: %s\n", s.Path)
		v, err := s.SchemaVersion(ctx)
		if err != nil {
			fmt.Fprintf(w, "  schema version: ERROR: %v\n", err)
			rep.Errors = append(rep.Errors, fmt.Sprintf("schema version: %v", err))
		} else {
			rep.Database.SchemaVersion = v
			fmt.Fprintf(w, "  schema version: %d\n", v)
		}
		id, err := s.DeviceID(ctx)
		if err != nil {
			fmt.Fprintf(w, "  device id: ERROR: %v\n", err)
			rep.Errors = append(rep.Errors, fmt.Sprintf("device id: %v", err))
		} else {
			rep.Database.DeviceID = id
			fmt.Fprintf(w, "  device id: %s\n", id)
		}

		doctorAccounts(ctx, w, s, &rep)

		fmt.Fprintln(w, "\nExtractor:")
		ext, origin, exErr := usage.LoadExtractor()
		if exErr != nil {
			fmt.Fprintf(w, "  load: ERROR: %v\n", exErr)
			rep.Errors = append(rep.Errors, fmt.Sprintf("extractor load: %v", exErr))
		} else {
			extractorPath, snapshotPath, _ := usage.ExtractorPaths()
			rep.Extractor = ext
			rep.ExtractorOrigin = string(origin)
			rep.ExtractorStatePath = extractorPath
			rep.ExtractorSnapshot = snapshotPath
			fmt.Fprintf(w, "  origin:    %s\n", origin)
			fmt.Fprintf(w, "  version:   %d\n", ext.Version)
			if ext.GeneratedAt != "" {
				fmt.Fprintf(w, "  generated: %s by %s\n", ext.GeneratedAt, ext.GeneratedBy)
			}
			fmt.Fprintf(w, "  fields:    %d\n", len(ext.Fields))
			fmt.Fprintf(w, "  state:     %s\n", extractorPath)
			fmt.Fprintf(w, "  snapshot:  %s\n", snapshotPath)
		}

		fmt.Fprintln(w, "\nTranscript coverage:")
		cov, covErr := s.CheckCoverage(ctx, store.CoverageOptions{ProjectsDir: doctorProjectsDir})
		if covErr != nil {
			fmt.Fprintf(w, "  ERROR: %v\n", covErr)
			rep.Errors = append(rep.Errors, fmt.Sprintf("coverage: %v", covErr))
		} else {
			rep.Coverage = cov
			printCoverageHuman(w, cov)
		}

		fmt.Fprintln(w, "\nHistory repair:")
		repairStats, repairErr := s.DedupeHistory(ctx, store.RepairOptions{
			WindowS: store.DefaultRepairWindowS,
		})
		if repairErr != nil {
			fmt.Fprintf(w, "  ERROR: %v\n", repairErr)
			rep.Errors = append(rep.Errors, fmt.Sprintf("history repair: %v", repairErr))
		} else {
			rep.HistoryRepair = &repairStats
			// covErr != nil means we don't know whether anything is
			// missing, so we can't claim ingest is done either; treat it
			// the same as "something is missing" and send them to ingest
			// first rather than risk recommending repair out of order.
			printHistoryRepairHuman(w, repairStats, covErr != nil || cov.AnyMissing())
		}

		if doctorJSON {
			printDoctorJSON(realOut, rep)
		}
		return nil
	},
}

// printCoverageHuman renders one line per shape plus a loud summary
// whenever any shape has a nonzero Missing count. Presentation only; all
// the counting (what's on disk, what's ingested, what's a legitimate
// skip) happens in store.CheckCoverage.
func printCoverageHuman(w io.Writer, cov store.CoverageReport) {
	for _, p := range cov.Unreadable {
		fmt.Fprintf(w, "  %s cannot be read, so it is not counted\n", p)
	}
	for _, row := range cov.Rows {
		flag := ""
		if row.Missing > 0 {
			flag = "  <-- MISSING"
		}
		fmt.Fprintf(w, "  %-15s on_disk=%-5d ingested=%-5d skipped=%-5d missing=%-5d%s\n",
			row.Shape, row.OnDisk, row.Ingested, row.Skipped, row.Missing, flag)
	}
	if cov.AnyMissing() {
		fmt.Fprintf(w, "  !! %d transcript file(s) on disk are not represented in the database.\n", cov.TotalMissing())
		fmt.Fprintln(w, "     run `bloodhound ingest --force` and re-check with `bloodhound doctor`.")
	}
}

// printHistoryRepairHuman reports the dedupe-history dry run and, when
// there is something to collapse, names the next command. ingestFirst
// makes that recommendation ordered rather than a menu: `ingest --force`
// dedupes on the real message.id/requestId, so any session whose JSONL
// still exists is fixed exactly by ingest and only approximately by this
// heuristic. Sending someone to repair while transcripts are still
// un-ingested bakes a timing guess into rows that could have been
// reconstructed precisely.
func printHistoryRepairHuman(w io.Writer, st store.RepairStats, ingestFirst bool) {
	fmt.Fprintf(w, "  %-15s in_scope=%-5s runs=%-5s turns=%-5s\n", "dedupe-history",
		fmtCount(int64(st.SessionsInScope)), fmtCount(int64(st.RunsCollapsed)), fmtCount(int64(st.TurnsRemoved)))
	if st.RunsCollapsed == 0 {
		fmt.Fprintln(w, "  no duplicate turns from the pre-fix ingester.")
		return
	}
	fmt.Fprintf(w, "  !! %s turn(s) across %s session(s) are counted twice, inflating history by %s tokens.\n",
		fmtCount(int64(st.TurnsRemoved)), fmtCount(int64(st.SessionsChanged)),
		fmtTokens(float64(st.RawTokensBefore-st.RawTokensAfter)))
	if ingestFirst {
		fmt.Fprintln(w, "     run `bloodhound ingest --force` first, then re-check with `bloodhound doctor`:")
		fmt.Fprintln(w, "     ingest repairs on-disk sessions exactly, this pass only estimates.")
		return
	}
	fmt.Fprintln(w, "     preview with `bloodhound repair --dedupe-history`,")
	fmt.Fprintln(w, "     then write it with `bloodhound repair --dedupe-history --apply`.")
}

func printDoctorJSON(w io.Writer, rep doctorReport) {
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		fmt.Fprintf(w, `{"error": %q}`+"\n", err.Error())
		return
	}
	fmt.Fprintln(w, string(b))
}

func init() {
	doctorCmd.Flags().BoolVar(&doctorJSON, "json", false, "emit JSON instead of human text")
	doctorCmd.Flags().StringVar(&doctorProjectsDir, "projects-dir", "",
		"override Claude Code projects dir for the coverage check (default: those of every watched config dir)")
	rootCmd.AddCommand(doctorCmd)
}

func errSuffix(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf(" (ERROR: %v)", err)
}

func dirExists(p string) bool {
	if p == "" {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func claudeBinaryStatus(override string) (string, string) {
	target := override
	if target == "" {
		target = "claude"
	}
	resolved, err := exec.LookPath(target)
	if err != nil {
		return target, "not found on PATH"
	}
	return resolved, "ok"
}

// doctorAccounts prints the accounts known to the database and, for each
// watched config dir, who its state file says is logged in. Read-only: it
// does not record the login, so a dir doctor sees before any ingest shows
// no account id yet.
func doctorAccounts(ctx context.Context, w io.Writer, s *store.Store, rep *doctorReport) {
	fmt.Fprintln(w, "\nAccounts:")
	accts, err := s.ListAccounts(ctx)
	if err != nil {
		fmt.Fprintf(w, "  list: ERROR: %v\n", err)
		rep.Errors = append(rep.Errors, fmt.Sprintf("accounts: %v", err))
		return
	}
	rep.Accounts = accts
	for _, a := range accts {
		fmt.Fprintf(w, "  #%d %s\n", a.ID, a.DisplayName())
	}

	logins, err := s.CurrentLogins(ctx)
	if err != nil {
		rep.Errors = append(rep.Errors, fmt.Sprintf("logins: %v", err))
	}
	current := map[string]int64{}
	for _, l := range logins {
		current[l.ConfigDir] = l.AccountID
	}

	cfg, err := config.Load()
	var dirs []string
	if err == nil {
		dirs, err = config.ClaudeConfigDirs(cfg)
	}
	if err != nil {
		fmt.Fprintf(w, "  claude_dirs: ERROR: %v\n", err)
		rep.Errors = append(rep.Errors, fmt.Sprintf("claude_dirs: %v", err))
		return
	}
	gone, err := config.UnavailableClaudeDirs(cfg)
	if err != nil {
		rep.Errors = append(rep.Errors, fmt.Sprintf("claude_dirs: %v", err))
	}
	// One dir can be there under several names, such as ~/.claude and its own.
	away := map[string]string{}
	for d, why := range gone {
		away[config.ClaudeDirKey(d)] = why
	}
	said := map[string]bool{}
	for _, d := range slices.Concat(dirs, slices.Sorted(maps.Keys(gone))) {
		key := config.ClaudeDirKey(d)
		if said[key] {
			continue
		}
		said[key] = true
		cd := doctorClaudeDir{Dir: d, StateFile: config.ClaudeStateFile(d), AccountID: current[key]}
		ident, err := account.Read(d)
		switch {
		case away[key] == config.ClaudeDirGone:
			cd.Error = away[key]
			fmt.Fprintf(w, "  dir %s: deleted or moved, only a link to it is left\n", d)
		case away[key] != "":
			cd.Error = away[key]
			fmt.Fprintf(w, "  dir %s: cannot be read now (%s), so its sessions are left alone until it can\n", d, away[key])
		case err != nil:
			cd.Error = err.Error()
			fmt.Fprintf(w, "  dir %s: ERROR: %v\n", d, err)
		case !ident.OAuth:
			fmt.Fprintf(w, "  dir %s: no subscription login (no /usage meter)\n", d)
		default:
			cd.AccountUUID, cd.OrgUUID, cd.OAuth = ident.AccountUUID, ident.OrgUUID, true
			who := "not observed yet"
			if cd.AccountID != 0 {
				who = fmt.Sprintf("account #%d", cd.AccountID)
			}
			fmt.Fprintf(w, "  dir %s: %s\n", d, who)
		}
		rep.ClaudeDirs = append(rep.ClaudeDirs, cd)
	}
}
