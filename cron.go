package main

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/0xERR0R/crony/healthchecks"
	"github.com/0xERR0R/crony/internal/ringbuf"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/robfig/cron/v3"
	log "github.com/sirupsen/logrus"
)

const (
	maxLogSize         = 1 * 1024 * 1024
	containerNameLabel = "container_name"
	successLabel       = "success"
)

//nolint:gochecknoglobals // prometheus metrics are conventionally package-level
var (
	executed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "crony_executed_count",
		Help: "Number of job executions",
	}, []string{containerNameLabel, successLabel})

	durationGauge = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "crony_last_duration_sec",
		Help: "last job duration in sec",
	}, []string{containerNameLabel, successLabel})

	lastExecutionGauge = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "crony_last_execution_ts",
		Help: "last job execution timestamp",
	}, []string{containerNameLabel, successLabel})
)

type ContainerJob struct {
	docker        *DockerClient
	containerName string
	mailConfig    *MailConfig
	hc            *healthchecks.Check
}

//nolint:funlen // job run orchestrates start/wait/logs/mail; splitting hurts readability
func (cj *ContainerJob) Run() {
	log.Debugf("starting execution of container '%s'", cj.containerName)

	startTime := time.Now()

	err := cj.docker.ContainerStart(cj.containerName)
	if err != nil {
		log.Errorf("can't start container '%s': %v", cj.containerName, err)

		return
	}

	cj.jobStarted()

	statusCh, errCh := cj.docker.ContainerWait(cj.containerName)
	var returnCode int64
	select {
	case err := <-errCh:
		if err != nil {
			log.Errorf("can't wait for the end of the execution of container '%s': %v", cj.containerName, err)

			return
		}
	case s := <-statusCh:
		returnCode = s.StatusCode
	}

	labels := prometheus.Labels{
		containerNameLabel: cj.containerName,
		successLabel:       strconv.FormatBool(returnCode == 0),
	}
	defer executed.With(labels).Inc()

	defer lastExecutionGauge.With(labels).Set(float64(startTime.Unix()))
	endTime := time.Now()
	jobDuration := endTime.Sub(startTime)

	defer durationGauge.With(labels).Set(jobDuration.Seconds())

	log.StandardLogger().Logf(logLevelForReturnCode(returnCode),
		"Execution of container '%s' finished with return code %d", cj.containerName, returnCode)

	out, err := cj.docker.ContainerLogs(cj.containerName, startTime)
	if err != nil {
		log.Errorf("can't retrieve logs for container '%s': %v", cj.containerName, err)
		out = io.NopCloser(strings.NewReader(fmt.Sprintf("can't retrieve logs for container '%s'", cj.containerName)))
	}

	log.Debug("using mail config: ", cj.mailConfig)

	stdOutBuf := ringbuf.New(maxLogSize)
	stdErrBuf := ringbuf.New(maxLogSize)
	_, err = stdcopy.StdCopy(stdOutBuf, stdErrBuf, out)
	if err != nil {
		log.Error("can't retrieve output streams: ", err)
	}

	stdout := stdOutBuf.String()
	stderr := stdErrBuf.String()

	cj.jobFinished(returnCode, fmt.Sprintf("%s\n%s", stdout, stderr))

	if cj.mailConfig.MailPolicy == Always || (cj.mailConfig.MailPolicy == OnError && returnCode != 0) {
		err = SendMail(cj.mailConfig, MailParams{
			ContainerName: cj.containerName,
			ReturnCode:    returnCode,
			Duration:      jobDuration,
			StdOut:        stdout,
			StdErr:        stderr,
		})
		if err != nil {
			log.Error("can't send mail: ", err)
		}
	}
}

func (cj *ContainerJob) jobFinished(returnCode int64, message string) {
	if cj.hc != nil {
		err := cj.hc.Ping(returnCode, message)
		if err != nil {
			log.Error("can't ping 'end' to hc.io: ", err)
		}
	}
}

func (cj *ContainerJob) jobStarted() {
	if cj.hc != nil {
		err := cj.hc.Start()
		if err != nil {
			log.Error("can't ping 'start' to hc.io: ", err)
		}
	}
}

func logLevelForReturnCode(returnCode int64) log.Level {
	if returnCode != 0 {
		return log.WarnLevel
	}

	return log.DebugLevel
}

type SkipLogger struct {
	containerName string
}

func (l *SkipLogger) Info(_ string, _ ...interface{}) {
	log.StandardLogger().Infof("skipping execution of container '%s', is still running", l.containerName)
}

func (l *SkipLogger) Error(err error, msg string, keysAndValues ...interface{}) {
	log.StandardLogger().Error(err, msg, keysAndValues)
}

func createAndStartCron() *cron.Cron {
	_ = prometheus.Register(executed)
	_ = prometheus.Register(lastExecutionGauge)
	_ = prometheus.Register(durationGauge)

	c := cron.New()
	c.Start()

	return c
}
