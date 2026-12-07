package bot

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/go-co-op/gocron/v2"
	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"
	"github.com/taufiq30s/chisa/internal/config"
	"github.com/taufiq30s/chisa/internal/currency"
	"github.com/taufiq30s/chisa/internal/music"
	"github.com/taufiq30s/chisa/internal/quiz"
	"github.com/taufiq30s/chisa/utils"
)

type Bot struct {
	Config    *config.Config
	Session   *discordgo.Session
	Music     music.MusicService
	Currency  currency.CurrencyService
	Quiz      quiz.QuizService
	Redis     *redis.Client
	scheduler gocron.Scheduler
}

// newDialer builds the websocket dialer used for both the gateway and voice
// connections. It exists to force IPv4: on hosts without a global IPv6 route,
// Discord voice endpoints advertise AAAA records, and Discord's voice
// handshake (discordgo voice.open) does not retry — one failed IPv6 dial
// leaves the connection stuck until waitUntilConnected times out with
// "timeout waiting for voice". Pinning the dial to tcp4 side-steps that
// entirely. HandshakeTimeout is shorter than the default 45s so a dead
// endpoint fails fast instead of eating the whole voice-wait budget.
func newDialer() *websocket.Dialer {
	dialer := *websocket.DefaultDialer
	dialer.Proxy = http.ProxyFromEnvironment
	dialer.HandshakeTimeout = 15 * time.Second
	dialer.NetDialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp4", addr)
	}
	return &dialer
}

// gatewayDeadAfter is how long the gateway watchdog tolerates the connection
// being down before restarting the process. discordgo self-detects a dead
// gateway after ~5 missed heartbeat ACKs (~3.5 min) and a normal reconnect
// finishes in under a minute, so 10 minutes means roughly two full failed
// reconnect cycles: definitely stuck, not a transient blip. Exiting lets
// docker-compose's restart policy recover the bot, which is exactly what a
// manual restart does today.
const gatewayDeadAfter = 10 * time.Minute

// wireGatewayLogging routes discordgo's internal logs (reconnect attempts,
// heartbeat failures, resume errors) into logs/*.txt. Without this they only
// reach stderr via the standard logger, so gateway errors never show up in
// the files we actually read.
func wireGatewayLogging(session *discordgo.Session) {
	session.LogLevel = discordgo.LogWarning
	discordgo.Logger = func(msgL, caller int, format string, a ...interface{}) {
		switch msgL {
		case discordgo.LogError:
			utils.ErrorLog.Printf("[DG] "+format, a...)
		case discordgo.LogWarning:
			utils.WarningLog.Printf("[DG] "+format, a...)
		default:
			utils.InfoLog.Printf("[DG] "+format, a...)
		}
	}
}

// checkGateway advances the watchdog state: ready sessions reset the timer,
// a fresh outage starts it, and an outage older than gatewayDeadAfter flags
// the process for exit.
func checkGateway(ready bool, downSince, now time.Time) (time.Time, bool) {
	if ready {
		return time.Time{}, false
	}
	if downSince.IsZero() {
		return now, false
	}
	if now.Sub(downSince) >= gatewayDeadAfter {
		return downSince, true
	}
	return downSince, false
}

// watchGateway exits the process when the gateway has been down for
// gatewayDeadAfter. discordgo's reconnect loop retries forever, so a
// half-open connection or persistently failing Open() leaves the process
// alive but the bot dead on Discord — the container stays "running" and the
// restart policy never fires. Exiting is the only way to hand recovery back
// to Docker.
func (chisa *Bot) watchGateway() {
	downSince := time.Time{}
	for {
		var exit bool
		downSince, exit = checkGateway(chisa.Session.DataReady, downSince, time.Now())
		if exit {
			utils.ErrorLog.Fatalf("gateway down for %v, exiting for docker restart\n", time.Since(downSince).Round(time.Minute))
		}
		time.Sleep(30 * time.Second)
	}
}

func (chisa *Bot) Start(token string, guildId string) {
	var wg sync.WaitGroup
	wg.Add(1)

	// Open bot connection and register handler
	go func() {
		defer wg.Done()

		session, err := discordgo.New("Bot " + token)
		if err != nil {
			utils.ErrorLog.Fatalf("Failed to created discord session: %s\n", err)
		}

		utils.InfoLog.Println("Connecting to discord...")
		session.Dialer = newDialer()
		wireGatewayLogging(session)
		session.AddHandler(func(s *discordgo.Session, _ *discordgo.Connect) {
			utils.InfoLog.Println("Gateway connected")
		})
		session.AddHandler(func(s *discordgo.Session, _ *discordgo.Disconnect) {
			utils.WarningLog.Println("Gateway disconnected")
		})
		session.AddHandler(func(s *discordgo.Session, _ *discordgo.Resumed) {
			utils.InfoLog.Println("Gateway resumed")
		})
		err = session.Open()
		if err != nil {
			utils.ErrorLog.Fatalf("Failed to open connection: %s\n", err)
		}
		utils.InfoLog.Println("Bot connection open")

		chisa.Session = session
	}()
	wg.Wait()

	go chisa.watchGateway()

	go func() {
		utils.InfoLog.Println("Creating Cron Job...")
		chisa.CreateJobs()
	}()
}

func (bot *Bot) Disconnect() {
	err := bot.Session.Close()
	if err != nil {
		utils.ErrorLog.Fatalf("Failed to close connection: %s\n", err)
	}
	utils.InfoLog.Println("Bot connection closed")
}

// StopJobs gracefully shuts down the cron scheduler.
func (bot *Bot) StopJobs() {
	if bot.scheduler != nil {
		if err := bot.scheduler.Shutdown(); err != nil {
			utils.ErrorLog.Printf("Error stopping cron scheduler: %v\n", err)
		} else {
			utils.InfoLog.Println("Cron scheduler stopped")
		}
	}
}

func (bot *Bot) InitializeMusicClient(wg *sync.WaitGroup, guildId string) {
	defer wg.Done()
	utils.InfoLog.Println("Connecting to music client...")

	musicBot, err := music.New(
		bot.Session,
		bot.Session.State.User.ID,
		guildId,
		bot.Redis,
	)
	if err != nil {
		utils.ErrorLog.Printf("Failed to create music client: %v\n", err)
		return
	}

	bot.Music = musicBot
}

func (bot *Bot) InitializeCurrencyClient(wg *sync.WaitGroup) {
	defer wg.Done()
	utils.InfoLog.Println("Connecting to currency client...")
	bot.Currency = currency.New(bot.Config.CurrencyProvider, bot.Config, bot.Redis)
}

func (bot *Bot) InitializeQuizService(wg *sync.WaitGroup) {
	defer wg.Done()
	utils.InfoLog.Println("Initializing quiz service...")
	manager := quiz.New(bot.Config.QuizWSPort)
	quiz.SetDiscordSession(bot.Session)
	quiz.StartServer(manager, bot.Config.QuizWSPort)
	bot.Quiz = manager
	utils.InfoLog.Printf("Quiz service ready (WS port %s)\n", bot.Config.QuizWSPort)
}
