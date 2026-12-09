package dockerhelper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
)

const recursiveRequirements = "bind backups require Docker CLI/Engine 25+, API 1.44+ and a Linux daemon kernel 5.12+; upgrade Docker/kernel and remove any older DOCKER_API_VERSION override"

type dockerVersion struct {
	Client, Server struct {
		Version, APIVersion, KernelVersion, OS string
	}
}

var versionPrefix = regexp.MustCompile(`^([0-9]+)\.([0-9]+)(?:\.|$|[-+])`)

func versionAtLeast(value string, major, minor int) bool {
	parts := versionPrefix.FindStringSubmatch(value)
	if len(parts) != 3 {
		return false
	}
	a, errA := strconv.Atoi(parts[1])
	b, errB := strconv.Atoi(parts[2])
	return errA == nil && errB == nil && (a > major || (a == major && b >= minor))
}

func (v dockerVersion) recursiveReadOnly() bool {
	return versionAtLeast(v.Client.Version, 25, 0) &&
		versionAtLeast(v.Server.Version, 25, 0) &&
		versionAtLeast(v.Client.APIVersion, 1, 44) &&
		versionAtLeast(v.Server.APIVersion, 1, 44) &&
		v.Server.OS == "linux" && versionAtLeast(v.Server.KernelVersion, 5, 12)
}

// Check the selected daemon, not this process's kernel. This preflight avoids
// known unsupported stops; the strict mount option remains authoritative at
// helper start (version checks cannot establish runtime/kernel capability).
func checkRecursiveReadOnly(ctx context.Context) error {
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	if !strings.HasPrefix(host, "unix:///") || os.Getenv("CAIRN_DOCKER_TRUST_SHARED_PATHS") != "1" {
		return errors.New("bind backups require a trusted local Unix Docker socket and CAIRN_DOCKER_TRUST_SHARED_PATHS=1")
	}
	cmd := exec.Command("docker", "--host", host, "version", "--format", "{{json .}}")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, io.Discard
	if err := borg.RunOwnedProcess(ctx, cmd); err != nil {
		return fmt.Errorf("cannot verify recursive read-only support (%s): %w", recursiveRequirements, err)
	}
	var version dockerVersion
	if err := json.Unmarshal(out.Bytes(), &version); err != nil || !version.recursiveReadOnly() {
		return errors.New(recursiveRequirements)
	}
	return nil
}
