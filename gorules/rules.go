package gorules

import (
	"github.com/quasilyte/go-ruleguard/dsl"
)

func OsFilePermissionRule(m dsl.Matcher) {
	m.Match(`os.$name($file, $number, 0777)`,
		`os.$name($file, 0777)`,
		`os.$name(0777)`,
		`os.$name($file, $number, os.ModePerm)`,
		`os.$name($file, os.ModePerm)`,
		`os.$name(os.ModePerm)`,
	).Report("os.$name called with file mode 0777 (ModePerm)")
}

func ForbidPanicsRule(m dsl.Matcher) {
	m.Match(`panic($_)`).Report("panics should not be manually used")
}

func NoUseOfTimeNowWithoutUTCRule(m dsl.Matcher) {
	m.Match(`$_ = time.Now()`,
		`$_ := time.Now()`,
		`$_.$_ = time.Now()`).
		Suggest("time.Now().UTC()").
		Report(`use UTC time when calling time.Now`)

	m.Match(`time.Now().$f()`,
		`time.Now().$f($_)`,
		`time.Now().$f($_, $_)`,
		`time.Now().$f($_, $_, $_)`).
		Where(!m["f"].Text.Matches("UTC")).
		Suggest("time.Now().UTC()").
		Report(`use UTC time when calling time.Now`)
}

// SolanaCLIByExitCodeRule: Solana CLI tools write to stderr on success (`solana program deploy`
// always prints the buffer recovery phrase), so a stderr-means-failure runner reports a landed
// deploy as failed. Run them only through common.ExecuteCLICommandByExitCode.
func SolanaCLIByExitCodeRule(m dsl.Matcher) {
	m.Match(`common.ExecuteCLICommand($bin, $*_)`,
		`ExecuteCLICommand($bin, $*_)`,
		`exec.Command($bin, $*_)`,
		`exec.CommandContext($_, $bin, $*_)`).
		Where(m["bin"].Text.Matches(`^"(solana|cargo-build-sbf|anchor)`)).
		Report(`run $bin through common.ExecuteCLICommandByExitCode: it writes to stderr on success`)
}
