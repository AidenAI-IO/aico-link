package devicecli

import (
	"fmt"
	"strings"
)

// Keep the root listing and subcommand help on the same command reference.
var commandUsage = []string{
	"look [--region X1 Y1 X2 Y2] [--save] [--dir DIRECTORY]",
	"wait [--change] [milliseconds]",
	"home", "back", "enter",
	"tap X Y [--mirror-ok]", "double-tap X Y [--mirror-ok]", "long-press X Y [--mirror-ok]",
	"orientation-set expected|mirror", "orientation-probe X Y",
	"swipe X1 Y1 X2 Y2 [milliseconds]", "drag X1 Y1 X2 Y2",
	"drag-start X Y", "drag-release X Y", "type [--at X Y] TEXT", "key KEY [KEY ...]",
	"app type TEXT", "app clipboard read", "app clipboard write TEXT",
	"app calendar query --from TIME --to TIME",
	"app calendar create --title TITLE --start-at TIME --end-at TIME [--all-day] [--location TEXT] [--notes TEXT] [--alarm-minutes-before N]",
	"app calendar delete --event-id ID",
	"app contacts query [--query TEXT] [--limit N]",
	"app contacts create --name NAME [--phone-number NUMBER] [--email ADDRESS] [--organization TEXT] [--notes TEXT]",
	"app contacts update --contact-id ID [--name NAME] [--phone-number NUMBER] [--email ADDRESS] [--organization TEXT] [--notes TEXT]",
	"app notification send --title TITLE [--body TEXT] [--schedule-at TIME] [--sound[=true|false]] [--badge N]",
	"app location get [--accuracy precise|coarse] [--address[=true|false]]",
	"app health query --metric NAME [--metric NAME ...] --from TIME --to TIME [--granularity hour|day|total]",
	"open APP", "url URL", "quick ACTION", "scroll DY", "move X Y",
}

var Usage = "Usage: device-cli [--url URL] COMMAND\n  " + strings.Join(commandUsage, "\n  ") + `
Run device-cli COMMAND --help for a focused command reference.
App commands use the available companion routes. Calendar and scheduled notification times use RFC3339 with a timezone.
Repeat --phone-number or --email to supply multiple values.
For chords, use key meta+a or key meta a. Use key '+' for a literal plus.
Coordinates range from 0 to 1000; decimals round to the nearest integer (ties up). Quote text as one shell argument.
look attaches the screen to the shell result; --region adds a detail crop, and --save
or --dir saves a JPEG and prints its path instead. wait pauses for 0–30000 ms (default: 2000 ms);
wait --change returns early when a meaningful screen change settles.
Exit status 0 means success; failures exit nonzero and report errors on stderr.
Stdout is empty for acknowledgements, prints a single string verbatim or a single
non-string value as JSON, and uses a JSON object for multiple result fields.`

// ContactCreateRule keeps a second contact from being created for someone the
// phone already has: the companion App saves whatever it is sent. A query
// returns 20 contacts by default and does not say when it left some out; 200 is
// the most the Android App returns in the background.
const ContactCreateRule = "Creating a contact never merges it with an existing one, so query the full name first with limit 200. A result that reaches its limit may hide more matches, so do not take it as proof that the person is new. If that person is already there with the same number or email, do not create another. If the name is there with different details, ask whether to update that contact or add a different person, unless the user already said; if you cannot ask, create nothing and report the match."

var helpNotes = map[string]string{
	"app":                "App commands use the available companion routes. Use --help on a group or action to narrow this list.",
	"app type":           "Paste into the focused field using only the companion App clipboard, then verify the field. There is no device-input fallback.",
	"app clipboard":      "Read prints the raw text (empty output is valid). Write an empty string to clear the clipboard.",
	"app clipboard read": "Print only the clipboard text, without adding a newline.",
	"app calendar":       "Use RFC3339 times with a timezone. For query, --start aliases --from and --end aliases --to.",
	"app contacts":       "Repeat --phone-number or --email to supply multiple values. " + ContactCreateRule,
	"app notification":   "Use an RFC3339 time with a timezone for --schedule-at. Omit it to send immediately; sound defaults to false.",
	"app location":       "Reads one fix. Accuracy defaults to precise; use coarse when the city or district is enough. The address is resolved on the phone unless --address=false.",
	"app health":         "Read-only. Metrics: steps, distance, active_energy, heart_rate, resting_heart_rate, sleep, body_mass, workouts. Granularity defaults to day (at most 92 days); hour covers at most 7 days, total at most 366. --start aliases --from and --end aliases --to.",
	"look":               "Attach the screen to the shell result at shell exit; --region also attaches a detail crop. --save (or --dir) saves a JPEG (default directory /tmp) and prints its path instead. Region coordinates are normalized to 0–1000.",
	"type":               "Enter text in the focused field through native insertion when available, otherwise the companion clipboard when usable, otherwise device input; native and clipboard entry verify the field. --at X Y taps the field first and waits for it to settle (at most 1 second).",
	"wait":               "Fixed delay: 0–30000 ms, default 2000 ms. With --change this is a maximum polling time: wait for a meaningful screen change to settle and print changed, stable, timed_out, elapsed_ms, samples and an optional reason as JSON. Zero samples means change is unknown. An Agent shell attaches one final screenshot. Standalone --change compares against its first fresh sample.",
	"tap":                "Coordinates are normalized to 0–1000. Wait 50 ms after a successful tap. Pass --mirror-ok when checking an unconfirmed landscape iPhone turn direction and the mirror point (1000-x, 1000-y) is also harmless.",
	"double-tap":         "Coordinates are normalized to 0–1000. Pass --mirror-ok when checking an unconfirmed landscape iPhone turn direction and the mirror point (1000-x, 1000-y) is also harmless.",
	"long-press":         "Coordinates are normalized to 0–1000. Pass --mirror-ok when checking an unconfirmed landscape iPhone turn direction and the mirror point (1000-x, 1000-y) is also harmless.",
	"orientation-set":    "Confirm or flip the landscape iPhone turn direction after observing a --mirror-ok touch: expected when it reacted at the red ring, mirror when it reacted at the blue ring.",
	"orientation-probe":  "Press a control that visibly highlights while pressed to detect the landscape iPhone turn direction automatically.",
	"key":                "All keys are pressed together as one chord: key meta+a or key meta a. Use separate key commands for a sequence. Use key '+' for a literal plus.",
	"quick":              "Use a semantic action such as app_switch, dismiss_panel, copy, or paste.",
}

// CommandHelp recognizes help only immediately after a command or group name.
// In particular a flag value or later text argument may itself be --help.
func CommandHelp(args []string) (text string, requested bool) {
	if len(args) == 0 {
		return "", false
	}
	var path []string
	switch {
	case args[0] == "help":
		path = args[1:]
	case args[len(args)-1] == "--help" || args[len(args)-1] == "-h":
		path = args[:len(args)-1]
	default:
		return "", false
	}
	if len(path) == 0 {
		return Usage, true
	}
	topic := strings.Join(path, " ")
	var lines []string
	var notes []string
	for _, usage := range commandUsage {
		name := usage
		words := strings.Fields(usage)
		for i, word := range words {
			if strings.HasPrefix(word, "[") || strings.HasPrefix(word, "--") || strings.Contains(word, "|") || word == strings.ToUpper(word) {
				name = strings.Join(words[:i], " ")
				break
			}
		}
		if name == topic || strings.HasPrefix(name, topic+" ") {
			lines = append(lines, "  device-cli "+usage)
		}
	}
	if len(lines) == 0 {
		return "", args[0] == "help"
	}
	for i := 1; i <= len(path); i++ {
		if note := helpNotes[strings.Join(path[:i], " ")]; note != "" {
			notes = append(notes, note)
		}
	}
	text = "Usage:\n" + strings.Join(lines, "\n")
	if len(notes) > 0 {
		text += "\n\n" + strings.Join(notes, "\n")
	}
	return text, true
}

// WithUsage appends the closest command reference to a parse error, so the
// caller can correct the command without a separate --help call.
func WithUsage(args []string, err error) error {
	if err == nil {
		return nil
	}
	var words []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") || len(words) == 3 {
			break
		}
		words = append(words, arg)
	}
	for n := len(words); n > 0; n-- {
		help, _ := CommandHelp(append(append([]string(nil), words[:n]...), "--help"))
		if help != "" {
			return fmt.Errorf("%w\n%s", err, help)
		}
	}
	return fmt.Errorf("%w\n%s", err, Usage)
}
