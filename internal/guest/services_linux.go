package guest

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
)

// serviceManager runs the services of the workspace. It holds them back
// until the host has delivered the secrets for the first time (EnvFile
// exists), so they start with the environment of a session. Its methods are
// called from the init loop only.
type serviceManager struct {
	logger *slog.Logger
	// launch starts the supervisor of a service.
	launch func(Service) serviceHandle
	ready  bool
	want   []Service
	// running are the supervisors by service name.
	running map[string]serviceHandle
	// interrupted, when set, reports a requested shutdown. A reload then
	// stops waiting for the services it replaces and starts nothing, so it
	// cannot delay the shutdown past the host's wait.
	interrupted func() bool
}

// serviceHandle is a running service supervisor.
type serviceHandle interface {
	service() Service
	// halt stops the supervisor and returns the processes of its service,
	// still to be stopped, or nil.
	halt() serviceProcs
	// release closes the output log and removes the cgroup once the service
	// is gone.
	release()
}

func newServiceManager(logger *slog.Logger, launch func(Service) serviceHandle) *serviceManager {
	return &serviceManager{logger: logger, launch: launch, running: map[string]serviceHandle{}}
}

// set replaces the services. Once the manager is ready it starts added
// services, stops removed ones and restarts the ones whose command changed;
// the others keep running.
func (m *serviceManager) set(services []Service) error {
	if err := validateServices(services); err != nil {
		return err
	}
	m.want = slices.Clone(services)
	if m.ready {
		m.sync()
	}
	return nil
}

// poll makes the manager ready, and starts the services, once envFile
// exists.
func (m *serviceManager) poll(envFile string) {
	if m.ready {
		return
	}
	if _, err := os.Stat(envFile); err != nil {
		return
	}
	m.ready = true
	m.sync()
}

func (m *serviceManager) sync() {
	var stale []serviceHandle
	for name, h := range m.running {
		i := slices.IndexFunc(m.want, func(s Service) bool { return s.Name == name })
		if i < 0 || !SameService(m.want[i], h.service()) {
			stale = append(stale, h)
			delete(m.running, name)
		}
	}
	stopServices(m.logger, stale, serviceTermWait, m.interrupted)
	for _, s := range m.want {
		if m.interrupted != nil && m.interrupted() {
			return
		}
		if _, ok := m.running[s.Name]; !ok {
			m.running[s.Name] = m.launch(s)
		}
	}
}

// stop stops every service. It is safe to call more than once.
func (m *serviceManager) stop() {
	if m == nil {
		return
	}
	handles := make([]serviceHandle, 0, len(m.running))
	for _, h := range m.running {
		handles = append(handles, h)
	}
	m.running = map[string]serviceHandle{}
	m.ready = false
	stopServices(m.logger, handles, serviceTermWait, nil)
}

// stopServices halts the supervisors, sends TERM to the processes of their
// services (their cgroups, or process groups without one), waits up to
// termWait for all of them to exit and kills what is left, which also ends
// processes that ignore TERM. When interrupted reports true, the wait for TERM
// ends and the rest are killed at once; nil never interrupts.
func stopServices(logger *slog.Logger, handles []serviceHandle, termWait time.Duration, interrupted func() bool) {
	type proc struct {
		name  string
		procs serviceProcs
	}
	// Every wait below runs for all services at once, so stopping many of
	// them takes no longer than stopping one; the VM shutdown counts on it.
	halted := make([]serviceProcs, len(handles))
	var wg sync.WaitGroup
	for i, h := range handles {
		wg.Go(func() { halted[i] = h.halt() })
	}
	wg.Wait()
	var procs []proc
	for i, h := range handles {
		if halted[i] != nil {
			procs = append(procs, proc{h.service().Name, halted[i]})
		}
		logger.Info("service stopped", "service", h.service().Name)
	}
	for _, p := range procs {
		p.procs.signal(logger, p.name, syscall.SIGTERM)
	}
	// Wait for every process, not only the one started: a wrapper such as sh
	// or npm may exit at once while the server it started still shuts down.
	deadline := time.Now().Add(termWait)
	for _, p := range procs {
		for p.procs.alive() && time.Now().Before(deadline) && (interrupted == nil || !interrupted()) {
			time.Sleep(10 * time.Millisecond)
		}
		if p.procs.alive() {
			logger.Warn("service ignored TERM, killing", "service", p.name)
		}
	}
	for _, p := range procs {
		wg.Go(func() { p.procs.kill(logger, p.name) })
	}
	wg.Wait()
	for _, h := range handles {
		wg.Go(h.release)
	}
	wg.Wait()
}

// groupAlive reports whether the process group pgid has a process left.
// Zombies count until the reaper collects them, which in the guest happens at
// once.
func groupAlive(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// signalService signals the process group led by pid. A group that is
// already gone is expected; any other failure is logged.
func signalService(logger *slog.Logger, name string, pid int, sig syscall.Signal) {
	if err := syscall.Kill(-pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		logger.Warn("signal service", "service", name, "pid", pid, "signal", sig.String(), "error", err)
	}
}

// serviceLoop is how a supervisor starts and watches its service; tests
// replace the process and the clock.
type serviceLoop struct {
	name string
	// start starts the service and returns its PID.
	start func() (int, error)
	// running reports whether the service process pid still runs.
	running func(pid int) bool
	// reap ends what is left of the service after the process pid exited:
	// its cgroup, or its process group without one.
	reap func(pid int)
	now  func() time.Time
	// wait sleeps d and reports true, or returns false as soon as stop is
	// closed.
	wait func(stop <-chan struct{}, d time.Duration) bool
}

// run keeps the service running until stop is closed: it starts it, watches
// it and starts it again after serviceBackoff when it exits.
func (l serviceLoop) run(logger *slog.Logger, stop <-chan struct{}) {
	var backoff time.Duration
	for {
		began := l.now()
		pid, err := l.start()
		if err != nil {
			logger.Error("start service", "service", l.name, "error", err)
		} else {
			logger.Info("service started", "service", l.name, "pid", pid, "log", ServiceLogPath(l.name))
			for l.running(pid) {
				if !l.wait(stop, servicePollEvery) {
					return
				}
			}
			logger.Warn("service exited", "service", l.name, "pid", pid, "ran", l.now().Sub(began).Round(time.Second), "log", ServiceLogPath(l.name))
			l.reap(pid)
		}
		backoff = serviceBackoff(backoff, l.now().Sub(began))
		if !l.wait(stop, backoff) {
			return
		}
	}
}

// serviceSupervisor keeps one service running.
type serviceSupervisor struct {
	svc    Service
	logger *slog.Logger
	stopCh chan struct{}
	done   chan struct{}
	log    *rotatingLog
	// cgroup holds the processes of the service; empty when the guest runs
	// services without cgroups.
	cgroup serviceCgroup
	mu     sync.Mutex
	// pid is the service started last; 0 before the first start and after
	// its group was reaped.
	pid int
	// outputs are the output pipes of its starts that are still open.
	outputs []*serviceOutput
}

func (s *serviceSupervisor) service() Service { return s.svc }

func (s *serviceSupervisor) release() {
	s.mu.Lock()
	outputs := s.outputs
	s.outputs = nil
	s.mu.Unlock()
	drainOutputs(s.logger, s.svc.Name, outputs, serviceDrainWait)
	_ = s.log.Close()
	if s.cgroup != "" {
		s.cgroup.remove(s.logger, s.svc.Name)
	}
}

func (s *serviceSupervisor) halt() serviceProcs {
	close(s.stopCh)
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	pid := s.pid
	s.pid = 0
	switch {
	case s.cgroup != "":
		return s.cgroup
	case pid > 0:
		return processGroup(pid)
	}
	return nil
}

// serviceRun is how the guest starts the processes of services: as the
// agent user, through `jailoc-guest run`, which adds EnvFile to env and looks
// the program up on its PATH, like a session.
type serviceRun struct {
	self string
	env  []string
	// envFile, when set, is read at every start and added to env, so the
	// wrapper already looks the program up on the PATH of env, env_file and
	// the secrets, as delivered last.
	envFile string
	dir     string
	// cred switches the service to the agent user; nil keeps the caller's.
	cred *syscall.Credential
	// cgroupRoot, when set, holds a cgroup per service that the service is
	// started into.
	cgroupRoot string
}

// cgroup returns the cgroup of svc, or "" without cgroups.
func (run serviceRun) cgroup(svc Service) serviceCgroup {
	if run.cgroupRoot == "" {
		return ""
	}
	return serviceCgroup(filepath.Join(run.cgroupRoot, svc.Name))
}

// serviceLauncher returns the launch function of the guest's service
// manager. The services run in workDir, or the agent's home when workDir is
// not a directory, with the session environment base.
func serviceLauncher(logger *slog.Logger, acct account, base []string, workDir string) (func(Service) serviceHandle, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("services: locate jailoc-guest: %w", err)
	}
	dir := workDir
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		dir = acct.home
	}
	env := slices.Concat(base, []string{
		"HOME=" + acct.home,
		"USER=" + acct.name,
		"LOGNAME=" + acct.name,
		"SHELL=" + acct.shell,
	})
	run := serviceRun{self: self, env: programLastWins(env), envFile: EnvFile, dir: dir, cred: &syscall.Credential{Uid: acct.uid, Gid: acct.gid}}
	if err := initServiceCgroups(serviceCgroupRoot); err != nil {
		logger.Warn("services run without cgroups; processes that leave their process group outlive a restart", "error", err)
	} else {
		run.cgroupRoot = serviceCgroupRoot
	}
	toAgent := func(path string) error { return chown(path, acct) }
	return func(svc Service) serviceHandle {
		return startServiceSupervisor(logger, svc, run, newRotatingLog(ServiceLogPath(svc.Name), serviceLogMax, toAgent))
	}, nil
}

func startServiceSupervisor(logger *slog.Logger, svc Service, run serviceRun, log *rotatingLog) *serviceSupervisor {
	s := &serviceSupervisor{
		svc:    svc,
		logger: logger,
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
		log:    log,
		cgroup: run.cgroup(svc),
	}
	loop := serviceLoop{
		name: svc.Name,
		start: func() (int, error) {
			// The earlier starts were reaped; an output one of them still
			// holds open belongs to a process that left the process group of
			// a service without a cgroup. Closed, so a service that keeps
			// exiting does not pile them up.
			s.mu.Lock()
			old := s.outputs
			s.outputs = nil
			s.mu.Unlock()
			if slices.ContainsFunc(old, func(o *serviceOutput) bool { return !o.finished() }) {
				logger.Warn("output of an earlier start still open, closing it", "service", svc.Name)
			}
			closeOutputs(old)
			pid, out, err := run.start(logger, svc, s.log)
			if err != nil {
				return 0, err
			}
			s.mu.Lock()
			s.pid = pid
			s.outputs = []*serviceOutput{out}
			s.mu.Unlock()
			return pid, nil
		},
		running: leaderRunning,
		reap: func(pid int) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.pid != pid {
				return
			}
			// Processes the service started may have left its process
			// group; the cgroup still holds them, and one left running
			// could keep a port the next start needs.
			if s.cgroup != "" {
				s.cgroup.kill(logger, svc.Name)
			} else {
				signalService(logger, svc.Name, pid, syscall.SIGKILL)
			}
			s.pid = 0
		},
		now: time.Now,
		wait: func(stop <-chan struct{}, d time.Duration) bool {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-stop:
				return false
			case <-t.C:
				return true
			}
		},
	}
	go func() {
		defer close(s.done)
		loop.run(logger, s.stopCh)
	}()
	return s
}

// tolerantLog writes the output of a service to its log and reports the
// first write that fails instead of returning it, so the copy goes on and
// the service keeps a reader on its output.
type tolerantLog struct {
	w      io.Writer
	logger *slog.Logger
	name   string
	failed bool
}

func (l *tolerantLog) Write(p []byte) (int, error) {
	if _, err := l.w.Write(p); err != nil && !l.failed {
		l.failed = true
		l.logger.Warn("write service log; its output is dropped until the log can be written", "service", l.name, "error", err)
	}
	return len(p), nil
}

// serviceOutput copies the output of one start of a service to its log until
// every process of the service has closed it.
type serviceOutput struct {
	r    *os.File
	done chan struct{}
}

func (o *serviceOutput) finished() bool {
	select {
	case <-o.done:
		return true
	default:
		return false
	}
}

// drainOutputs waits up to wait for the outputs to be copied to the log, so
// what a service wrote last is not lost when the log is closed. Outputs still
// open then, held by processes that outlived the service, are closed.
func drainOutputs(logger *slog.Logger, name string, outputs []*serviceOutput, wait time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for _, o := range outputs {
		select {
		case <-o.done:
		case <-timer.C:
			logger.Warn("service output still open, closing its log", "service", name)
			closeOutputs(outputs)
			return
		}
	}
}

// closeOutputs closes the outputs and waits for their copies to end.
func closeOutputs(outputs []*serviceOutput) {
	for _, o := range outputs {
		_ = o.r.Close()
	}
	for _, o := range outputs {
		<-o.done
	}
}

// start starts svc in its own session and process group, and in its cgroup
// when the guest has them, with its output going to log. Its exit status is
// collected by the reaper, so it is tracked by PID only.
func (run serviceRun) start(logger *slog.Logger, svc Service, log io.Writer) (int, *serviceOutput, error) {
	attr := &syscall.SysProcAttr{Setsid: true, Credential: run.cred}
	if cg := run.cgroup(svc); cg != "" {
		dir, err := cg.open(logger, svc.Name)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = dir.Close() }()
		attr.UseCgroupFD = true
		attr.CgroupFD = int(dir.Fd()) //nolint:gosec // G115: file descriptors fit in int
	}
	r, w, err := os.Pipe()
	if err != nil {
		return 0, nil, fmt.Errorf("create output pipe: %w", err)
	}
	args := append([]string{"run", "-C", run.dir, "--"}, svc.Argv...)
	cmd := exec.Command(run.self, args...) //nolint:gosec // G204: jailoc-guest itself; the service command comes from the host configuration
	cmd.Env = run.env
	if run.envFile != "" {
		cmd.Env = programLastWins(slices.Concat(run.env, readEnvFile(run.envFile)))
	}
	cmd.Dir = run.dir
	cmd.Stdout = w
	cmd.Stderr = w
	cmd.SysProcAttr = attr
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		_ = r.Close()
		return 0, nil, fmt.Errorf("start: %w", err)
	}
	out := &serviceOutput{r: r, done: make(chan struct{})}
	go func() {
		defer close(out.done)
		// Ends when every process of the service has closed the pipe, or
		// closeOutputs closes it. A log that cannot be written must not end
		// it: the service would get SIGPIPE on its next write.
		_, _ = io.Copy(&tolerantLog{w: log, logger: logger, name: svc.Name}, r)
		_ = r.Close()
	}()
	return cmd.Process.Pid, out, nil
}
