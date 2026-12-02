package kinetica

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
	"gopkg.in/yaml.v2"
)

var (
	// loggerMu guards logger, the logger every client of the process shares
	// once a configuration file has given one, consoleLogger and
	// logLevelSet.
	loggerMu sync.Mutex
	logger   *zap.Logger
	// consoleLogger is the logger the clients share while no configuration
	// file has given one, built on first use.
	consoleLogger *zap.Logger
	// logLevel is the level both loggers log at: INFO, then a configuration
	// file's, until SetLogLevel sets another.
	logLevel = zap.NewAtomicLevelAt(zapcore.InfoLevel)
	// logLevelSet records that SetLogLevel has set logLevel, which a
	// configuration file read after then does not change.
	logLevelSet          bool
	maxSize              = 10
	maxBackups           = 5
	maxAge               = 10
	defaultLogConfigFile = "./kinetica/log_config.yaml"
)

// logLevelOff is the level of a logger that logs nothing, named OFF.
const logLevelOff = zapcore.FatalLevel + 1

// logLevelTrace is the level of the client's finest lines, named TRACE: one
// below debug, for lines written for every request or page of results. zap
// names no such level, and a logger at debug does not log it.
const logLevelTrace = zapcore.DebugLevel - 1

// logTrace logs a message at the trace level, formatting it only if logger
// logs at that level. The caller reported for it is the code that called
// logTrace.
func logTrace(logger *zap.Logger, format string, args ...any) {
	if !logger.Core().Enabled(logLevelTrace) {
		return
	}
	logger.WithOptions(zap.AddCallerSkip(1)).Log(logLevelTrace, fmt.Sprintf(format, args...))
}

// traceLevelEncoder returns encode with the trace level written by name:
// as encode writes the debug level, with "trace" in place of "debug" in
// the same case. A nil encode is returned as it is.
func traceLevelEncoder(encode zapcore.LevelEncoder) zapcore.LevelEncoder {
	if encode == nil {
		return nil
	}
	return func(level zapcore.Level, enc zapcore.PrimitiveArrayEncoder) {
		if level != logLevelTrace {
			encode(level, enc)
			return
		}
		var debug levelText
		encode(zapcore.DebugLevel, &debug)
		enc.AppendString(strings.NewReplacer("DEBUG", "TRACE", "debug", "trace").Replace(debug.text))
	}
}

// levelText keeps the text a level encoder writes for a level. It holds
// strings only, which is what the level encoders write.
type levelText struct {
	zapcore.PrimitiveArrayEncoder
	text string
}

func (t *levelText) AppendString(text string) { t.text = text }

// logLevelsByName are the levels SetLogLevel takes, by name.
var logLevelsByName = map[string]zapcore.Level{
	"TRACE": logLevelTrace,
	"DEBUG": zapcore.DebugLevel,
	"INFO":  zapcore.InfoLevel,
	"WARN":  zapcore.WarnLevel,
	"ERROR": zapcore.ErrorLevel,
	"OFF":   logLevelOff,
}

// SetLogLevel sets, at run time, the level of the logger that every
// connection without a logger of its own shares (see
// KineticaOptions.SetLogger): the one built from the log configuration
// file, or the console logger used when there is none, which logs at INFO
// until a level is set. level is one of these
// names, in any case: TRACE, DEBUG, INFO, WARN, ERROR or OFF. TRACE is a
// level of its own below DEBUG, one below zap.DebugLevel, at which the
// client also logs each request it sends, each JSON response and each page
// of SQL results. A level set here outlasts the configuration
// file's, whether that is read before or after. Any other name is refused
// with a KindConfig error that lists the valid names, logged as a warning,
// and the level is left as it was.
func SetLogLevel(level string) error {
	zapLevel, ok := logLevelsByName[strings.ToUpper(level)]
	if !ok {
		message := fmt.Sprintf("Invalid log level '%s'. Valid levels are: TRACE, DEBUG, INFO, WARN, ERROR, OFF", level)
		packageLogger().Warn(message)
		return NewError(KindConfig, message)
	}
	loggerMu.Lock()
	defer loggerMu.Unlock()
	logLevel.SetLevel(zapLevel)
	logLevelSet = true
	return nil
}

// LogLevel returns the level of the logger that every connection without a
// logger of its own shares, whether built from the log configuration file
// or the console logger used when there is none. Setting it changes what
// they log at once, as SetLogLevel does; as a zap.AtomicLevel it can also be
// served over HTTP.
func LogLevel() zap.AtomicLevel {
	return logLevel
}

// loggerFor returns the logger a connection made with options logs to: the
// one the options give, or else the one the clients share (see
// createLogger).
func loggerFor(options *KineticaOptions) *zap.Logger {
	if options.logger != nil {
		return options.logger
	}
	return createLogger(options)
}

// packageLogger returns the logger the clients share, for code that runs
// outside any one client: the one a configuration file has given, or the
// console logger while none has.
func packageLogger() *zap.Logger {
	loggerMu.Lock()
	defer loggerMu.Unlock()
	if logger == nil {
		return sharedConsoleLogger()
	}
	return logger
}

// sharedConsoleLogger returns the logger the clients share while no
// configuration file has given one, building it on first use: it writes to
// standard output at logLevel. Caller holds loggerMu.
func sharedConsoleLogger() *zap.Logger {
	if consoleLogger == nil {
		consoleLogger = newConsoleLogger(os.Stdout)
	}
	return consoleLogger
}

// newConsoleLogger returns a logger that writes each entry to w as a line
// of text, its time, its level, the file and line of the code that logged
// it and its message, at logLevel.
func newConsoleLogger(w zapcore.WriteSyncer) *zap.Logger {
	encoder := zapcore.NewConsoleEncoder(zapcore.EncoderConfig{
		TimeKey:        "ts",
		LevelKey:       "level",
		CallerKey:      "caller",
		MessageKey:     "msg",
		LineEnding:     zapcore.DefaultLineEnding,
		EncodeTime:     zapcore.TimeEncoderOfLayout("2006-01-02 15:04:05.000"),
		EncodeLevel:    traceLevelEncoder(zapcore.CapitalLevelEncoder),
		EncodeCaller:   zapcore.ShortCallerEncoder,
		EncodeDuration: zapcore.StringDurationEncoder,
	})
	return zap.New(zapcore.NewCore(encoder, zapcore.Lock(w), logLevel), zap.AddCaller())
}

func parseNumber(s string, fallback int) int {
	v, err := strconv.Atoi(s)
	if err == nil {
		return v
	}
	return fallback
}

// createLogger returns the logger the clients of this process share, building
// it from the YAML configuration file the options name, or from the default
// one, on first use. It never returns nil; with no usable configuration it
// returns the console logger, which logs at INFO until SetLogLevel sets
// another level, and a configuration file found by a later connection still
// takes over from it.
func createLogger(options *KineticaOptions) *zap.Logger {
	loggerMu.Lock()
	defer loggerMu.Unlock()
	if logger != nil {
		return logger
	}
	built := loggerFromConfigFile(options.LogConfigFile)
	if built == nil && options.LogConfigFile != defaultLogConfigFile {
		built = loggerFromConfigFile(defaultLogConfigFile)
	}
	if built == nil {
		return sharedConsoleLogger()
	}
	logger = built
	return logger
}

// loggerFromConfigFile builds a logger from a zap YAML configuration, with
// "stdout" and "lumberjack://" output paths, or returns nil if the file
// cannot be read or names no usable output. The logger logs at logLevel,
// which takes the file's level unless SetLogLevel has set one. Each entry
// carries the file and line of the code that logged it, under the encoder
// configuration's callerKey, unless the file sets disableCaller or names no
// such key. Caller holds loggerMu.
func loggerFromConfigFile(path string) *zap.Logger {
	if path == "" {
		return nil
	}
	yamlFile, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var logConfig zap.Config
	if err := yaml.Unmarshal(yamlFile, &logConfig); err != nil {
		return nil
	}

	// The file's level, unless one has been set at run time; the logger
	// follows any later change of it
	if !logLevelSet && logConfig.Level != (zap.AtomicLevel{}) {
		logLevel.SetLevel(logConfig.Level.Level())
	}
	// The caller is written in its short form when the file names a key for
	// it but no form
	if logConfig.EncoderConfig.CallerKey != "" && logConfig.EncoderConfig.EncodeCaller == nil {
		logConfig.EncoderConfig.EncodeCaller = zapcore.ShortCallerEncoder
	}
	logConfig.EncoderConfig.EncodeLevel = traceLevelEncoder(logConfig.EncoderConfig.EncodeLevel)
	var options []zap.Option
	if !logConfig.DisableCaller {
		options = append(options, zap.AddCaller())
	}
	var cores []zapcore.Core
	level := logLevel
	for _, path := range logConfig.OutputPaths {
		switch {
		case path == "stdout" || path == "stderror":
			cores = append(cores, zapcore.NewCore(zapcore.NewConsoleEncoder(logConfig.EncoderConfig),
				zapcore.AddSync(os.Stdout), level))
		case strings.HasPrefix(path, "lumberjack://"):
			logFilePath, err := url.Parse(path)
			if err != nil {
				continue
			}
			filename := strings.TrimLeft(logFilePath.Path, "/")
			if filename == "" {
				continue
			}
			q := logFilePath.Query()
			file := &lumberjack.Logger{
				Filename:   filename,
				MaxSize:    parseNumber(q.Get("maxSize"), maxSize),
				MaxAge:     parseNumber(q.Get("maxAge"), maxAge),
				MaxBackups: parseNumber(q.Get("maxBackups"), maxBackups),
			}
			cores = append(cores, zapcore.NewCore(zapcore.NewJSONEncoder(logConfig.EncoderConfig),
				zapcore.AddSync(file), level))
		}
	}
	if len(cores) == 0 {
		return nil
	}
	return zap.New(zapcore.NewTee(cores...), options...)
}
