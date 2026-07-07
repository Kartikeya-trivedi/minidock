package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/tabwriter"

	"minidock/internal/api"
	"minidock/internal/version"
)

// ctx is a convenience: all client calls are short-lived and cancelled when the
// process exits, so a background context is fine for a learning CLI.
func ctx() context.Context { return context.Background() }

// ----------------------------------------------------------------------------
// version
// ----------------------------------------------------------------------------

func cmdVersion(args []string) error {
	fmt.Println("Client:")
	fmt.Printf("  Version:  %s\n", version.Version)
	fmt.Printf("  OS/Arch:  %s/%s\n", runtime.GOOS, runtime.GOARCH)

	c := api.NewClient()
	v, err := c.Version(ctx())
	fmt.Println("Daemon:")
	if err != nil {
		fmt.Printf("  not reachable at %s\n", c.Endpoint())
		fmt.Println("  start it (Linux/WSL2) with: sudo minidockd")
		return nil
	}
	fmt.Printf("  Version:  %s\n", v.Server)
	fmt.Printf("  API:      %s\n", v.APIVersion)
	fmt.Printf("  OS/Arch:  %s/%s\n", v.OS, v.Arch)
	fmt.Printf("  Go:       %s\n", v.Go)
	return nil
}

// ----------------------------------------------------------------------------
// run
// ----------------------------------------------------------------------------

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	name := fs.String("name", "", "container name")
	hostname := fs.String("hostname", "", "hostname inside the container")
	memory := fs.String("memory", "", "memory limit, e.g. 64m, 1g")
	cpus := fs.Float64("cpus", 0, "CPU limit in cores, e.g. 0.5")
	pids := fs.Int64("pids", 0, "max number of processes")
	detach := fs.Bool("d", false, "run detached: print the id and return")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: minidock run [flags] <image> [command...]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		fs.Usage()
		return fmt.Errorf("missing image")
	}

	req := api.ContainerCreateRequest{
		Image:    fs.Arg(0),
		Cmd:      fs.Args()[1:],
		Name:     *name,
		Hostname: *hostname,
	}
	res := api.ResourcesSpec{PidsMax: *pids}
	if *memory != "" {
		b, err := parseSize(*memory)
		if err != nil {
			return err
		}
		res.MemoryBytes = b
	}
	if *cpus > 0 {
		res.CPUMax = fmt.Sprintf("%d 100000", int64(*cpus*100000))
	}
	req.Resources = res

	c := api.NewClient()
	id, err := c.ContainerCreate(ctx(), req)
	if err != nil {
		return err
	}
	if err := c.ContainerStart(ctx(), id); err != nil {
		return err
	}
	if *detach {
		fmt.Println(id)
		return nil
	}

	// Foreground: attach to the log stream until the container stops. (Note:
	// stdin/TTY attach — `-it` — is a documented TODO; this streams output only.)
	rc, err := c.ContainerLogs(ctx(), id, true)
	if err == nil {
		_, _ = io.Copy(os.Stdout, rc)
		rc.Close()
	}
	if ins, err := c.ContainerInspect(ctx(), id); err == nil && ins.ExitCode != 0 {
		os.Exit(ins.ExitCode)
	}
	return nil
}

// ----------------------------------------------------------------------------
// ps
// ----------------------------------------------------------------------------

func cmdPS(args []string) error {
	list, err := api.NewClient().ContainerList(ctx())
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "CONTAINER ID\tIMAGE\tCOMMAND\tSTATUS\tPID\tNAME")
	for _, c := range list {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\n",
			short(c.ID), c.Image, c.Command, statusText(c), c.Pid, c.Name)
	}
	return w.Flush()
}

func statusText(c api.ContainerSummary) string {
	if c.Status == "stopped" {
		return fmt.Sprintf("stopped (%d)", c.ExitCode)
	}
	return c.Status
}

// ----------------------------------------------------------------------------
// start / stop / kill
// ----------------------------------------------------------------------------

func cmdStart(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: minidock start <container>...")
	}
	c := api.NewClient()
	for _, id := range args {
		if err := c.ContainerStart(ctx(), id); err != nil {
			fmt.Fprintln(os.Stderr, "start:", err)
			continue
		}
		fmt.Println(id)
	}
	return nil
}

func cmdStop(args []string) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	timeout := fs.Int("t", 10, "seconds to wait before SIGKILL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return fmt.Errorf("usage: minidock stop [-t secs] <container>...")
	}
	c := api.NewClient()
	for _, id := range fs.Args() {
		if err := c.ContainerStop(ctx(), id, *timeout); err != nil {
			fmt.Fprintln(os.Stderr, "stop:", err)
			continue
		}
		fmt.Println(id)
	}
	return nil
}

func cmdKill(args []string) error {
	fs := flag.NewFlagSet("kill", flag.ContinueOnError)
	sig := fs.String("s", "KILL", "signal to send (KILL, TERM, INT)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return fmt.Errorf("usage: minidock kill [-s SIGNAL] <container>...")
	}
	c := api.NewClient()
	for _, id := range fs.Args() {
		if err := c.ContainerKill(ctx(), id, *sig); err != nil {
			fmt.Fprintln(os.Stderr, "kill:", err)
			continue
		}
		fmt.Println(id)
	}
	return nil
}

// ----------------------------------------------------------------------------
// logs / exec / inspect
// ----------------------------------------------------------------------------

func cmdLogs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	follow := fs.Bool("f", false, "follow log output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: minidock logs [-f] <container>")
	}
	rc, err := api.NewClient().ContainerLogs(ctx(), fs.Arg(0), *follow)
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = io.Copy(os.Stdout, rc)
	return err
}

func cmdExec(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: minidock exec <container> <command> [args...]")
	}
	rc, err := api.NewClient().ContainerExec(ctx(), args[0], args[1:])
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = io.Copy(os.Stdout, rc)
	return err
}

func cmdInspect(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: minidock inspect <container>")
	}
	ins, err := api.NewClient().ContainerInspect(ctx(), args[0])
	if err != nil {
		return err
	}
	b, _ := json.MarshalIndent(ins, "", "  ")
	fmt.Println(string(b))
	return nil
}

// ----------------------------------------------------------------------------
// rm
// ----------------------------------------------------------------------------

func cmdRM(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: minidock rm <container>...")
	}
	c := api.NewClient()
	for _, id := range args {
		if err := c.ContainerRemove(ctx(), id); err != nil {
			fmt.Fprintln(os.Stderr, "rm:", err)
			continue
		}
		fmt.Println(id)
	}
	return nil
}

// ----------------------------------------------------------------------------
// images / import / build / rmi
// ----------------------------------------------------------------------------

func cmdImages(args []string) error {
	imgs, err := api.NewClient().ImageList(ctx())
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "REPOSITORY\tTAG\tIMAGE ID\tLAYERS")
	for _, i := range imgs {
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\n", i.Repo, i.Tag, short(i.ID), i.Layers)
	}
	return w.Flush()
}

func cmdImport(args []string) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	cmdFlag := fs.String("cmd", "/bin/sh", "default command stored in the image")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: minidock import [-cmd \"/bin/sh\"] <rootfs.tar[.gz]> <repo:tag>")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		fs.Usage()
		return fmt.Errorf("need <tarball> and <repo:tag>")
	}
	abs, err := filepath.Abs(fs.Arg(0)) // the daemon reads this path, so make it absolute
	if err != nil {
		return err
	}
	img, err := api.NewClient().ImageImport(ctx(), api.ImageImportRequest{
		TarPath: abs, Ref: fs.Arg(1), Cmd: strings.Fields(*cmdFlag),
	})
	if err != nil {
		return err
	}
	fmt.Printf("Imported %s (%s)\n", img.Repo+":"+img.Tag, short(img.ID))
	return nil
}

func cmdBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	file := fs.String("f", "Minifile", "path to the Minifile")
	tag := fs.String("t", "", "name:tag for the built image (required)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: minidock build -t <repo:tag> [-f Minifile] [context-dir]")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tag == "" {
		fs.Usage()
		return fmt.Errorf("-t <repo:tag> is required")
	}
	contextDir := "."
	if fs.NArg() >= 1 {
		contextDir = fs.Arg(0)
	}
	mf := *file
	if mf == "Minifile" {
		if _, err := os.Stat(mf); os.IsNotExist(err) {
			mf = filepath.Join(contextDir, "Minifile")
		}
	}
	absMf, _ := filepath.Abs(mf)
	absCtx, _ := filepath.Abs(contextDir)

	res, err := api.NewClient().ImageBuild(ctx(), api.ImageBuildRequest{
		Minifile: absMf, Context: absCtx, Tag: *tag,
	})
	if err != nil {
		return err
	}
	for _, step := range res.Steps {
		fmt.Println(" ->", step)
	}
	fmt.Printf("Built %s (%s)\n", res.Ref, short(res.ID))
	return nil
}

func cmdRMI(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: minidock rmi <repo:tag>...")
	}
	c := api.NewClient()
	for _, ref := range args {
		if err := c.ImageRemove(ctx(), ref); err != nil {
			fmt.Fprintln(os.Stderr, "rmi:", err)
			continue
		}
		fmt.Println(ref)
	}
	return nil
}

// ----------------------------------------------------------------------------
// helpers
// ----------------------------------------------------------------------------

// short trims an id (optionally "sha256:"-prefixed) to 12 chars for display.
func short(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// parseSize converts "64m", "1g", "512k" or a raw byte count into bytes.
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "k"):
		mult, s = 1<<10, strings.TrimSuffix(s, "k")
	case strings.HasSuffix(s, "m"):
		mult, s = 1<<20, strings.TrimSuffix(s, "m")
	case strings.HasSuffix(s, "g"):
		mult, s = 1<<30, strings.TrimSuffix(s, "g")
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q (try 64m, 1g, 512k, or a byte count)", s)
	}
	return n * mult, nil
}
