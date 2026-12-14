// whatsapp-calls: places WhatsApp voice calls for the WhatsApp gateway, from a second linked
// device on the gateway's number (Baileys for the connection, baileys-voip for the calls).
//
// It listens only on a Unix socket that the gateway's group can reach, and trusts whoever
// connects: API keys, the per-app calling switch, limits and the log are the gateway's job.
// It never answers or declines calls to the number (the phone keeps ringing as usual), and it
// ignores messages.
//
// Internal API (JSON):
//   GET  /status                 the linked device: unlinked | connecting | qr | open
//   POST /link                   start linking (a QR code appears in /status)
//   POST /link/code {phone}      a pairing code instead of the QR code
//   POST /unlink                 log the device out and forget it
//   POST /calls {to, mode, text?, ringSeconds?}   mode: live (audio over /audio), say, ring
//   GET  /calls/:id              a call's state
//   GET  /calls/:id/wait         the same, once the call has ended (at most 15 minutes)
//   POST /calls/:id/hangup
//   GET  /calls/:id/audio        WebSocket for a live call: s16le mono 16 kHz both ways, and
//                                JSON text messages ({"type":"state",...}, {"type":"hangup"})
//   GET  /tts                    the voice that reads messages out: ElevenLabs or espeak-ng
//   PUT  /tts/key {key}          check an ElevenLabs API key and save it; DELETE /tts/key forgets it
//   GET  /tts/voices             ElevenLabs' free (default) voices; these two work without a key too
//   PUT  /tts {voiceId, modelId} the voice and model to use
//   GET  /tts/voices/:id/preview ElevenLabs' own sample of a voice (MP3; costs no credits)
//   POST /tts/try {voiceId, modelId, text}   a sentence read by that voice (WAV; costs credits)
import { spawn } from 'node:child_process'
import { chmodSync, chownSync, existsSync, mkdirSync, readFileSync, renameSync, rmSync, unlinkSync, writeFileSync } from 'node:fs'
import { createServer } from 'node:http'
import { createRequire } from 'node:module'
import { join } from 'node:path'
import { Readable } from 'node:stream'
import makeWASocket, { DisconnectReason, makeCacheableSignalKeyStore, useMultiFileAuthState } from 'baileys'
import {
	AudioPlayerStatus,
	AudioResource,
	CallStatus,
	createAudioPlayer,
	createAudioResource,
	createCallManager,
	FRAME_SAMPLES,
	SAMPLE_RATE,
	StreamType
} from 'baileys-voip'
import pino from 'pino'
import { WebSocketServer } from 'ws'

const SOCKET = process.env.CALLS_SOCKET || '/run/whatsapp-calls/calls.sock'
const SOCKET_GROUP = process.env.CALLS_SOCKET_GROUP || 'wa-calls'
const STATE = process.env.CALLS_STATE || '/var/lib/whatsapp-calls'
const AUTH = join(STATE, 'auth')
const FFMPEG = process.env.FFMPEG_PATH || 'ffmpeg'
const TTS_VOICE = process.env.CALLS_TTS_VOICE || 'en-us'
const TTS_SPEED = String(Number(process.env.CALLS_TTS_SPEED) || 150)
const MAX_ACTIVE = Number(process.env.CALLS_MAX_ACTIVE) || 2
const MAX_TEXT = 500
const LIVE_MAX_SECONDS = 3600
const SAY_MAX_SECONDS = 300
const LIVE_ATTACH_SECONDS = 20 // a live call hangs up if no browser attaches its audio by then
const KEEP_ENDED_MS = 15 * 60 * 1000
const MIC_QUEUE_FRAMES = 8 // 480 ms: older microphone audio is dropped rather than delayed

const logger = pino({ level: process.env.LOG_LEVEL || 'warn' })
const log = (msg, extra) => console.log(extra ? `${msg} ${JSON.stringify(extra)}` : msg)

process.on('unhandledRejection', error => log('unhandled rejection', { error: String(error?.stack ?? error) }))

// ---- The linked device -------------------------------------------------------------------

let sock
let manager
let wantConnected = false
let attempts = 0
let reconnectTimer
const session = { status: 'unlinked', qr: undefined, me: undefined, lastError: undefined, since: Date.now() }

const userOf = jid => (jid ? jid.replace(/:\d+@/, '@') : undefined)

function setStatus(status, extra = {}) {
	Object.assign(session, { status, since: Date.now() }, extra)
}

function registered() {
	try {
		return Boolean(JSON.parse(readFileSync(join(AUTH, 'creds.json'), 'utf8')).me)
	} catch {
		return false
	}
}

function wipeAuth() {
	rmSync(AUTH, { recursive: true, force: true })
}

async function connect() {
	clearTimeout(reconnectTimer)
	mkdirSync(AUTH, { recursive: true, mode: 0o700 })
	const { state, saveCreds } = await useMultiFileAuthState(AUTH)
	const socket = makeWASocket({
		auth: { creds: state.creds, keys: makeCacheableSignalKeyStore(state.keys, logger) },
		logger,
		markOnlineOnConnect: false,
		syncFullHistory: false,
		generateHighQualityLinkPreview: false
	})
	sock = socket
	setStatus('connecting', { qr: undefined })
	socket.ev.on('creds.update', saveCreds)
	socket.ev.on('connection.update', update => {
		if (sock !== socket) return
		if (update.qr) setStatus('qr', { qr: update.qr })
		if (update.connection === 'open') {
			attempts = 0
			setStatus('open', { qr: undefined, lastError: undefined, me: userOf(socket.user?.id) })
			log(`linked as …${String(session.me ?? '').split('@')[0].slice(-4)}`)
			attachCalls(socket)
		}
		if (update.connection === 'close') {
			const code = update.lastDisconnect?.error?.output?.statusCode
			const why = update.lastDisconnect?.error?.message ?? `code ${code}`
			detachCalls('the linked device lost its connection')
			if (code === DisconnectReason.loggedOut) {
				sock = undefined
				wantConnected = false
				wipeAuth()
				setStatus('unlinked', { qr: undefined, me: undefined, lastError: 'Unlinked (logged out from the phone)' })
				log('logged out; the device is unlinked')
				return
			}
			if (!wantConnected) {
				sock = undefined
				setStatus('unlinked', { qr: undefined })
				return
			}
			if (!registered() && code !== DisconnectReason.restartRequired) {
				// The QR codes ran out without being scanned: stop, rather than make new ones forever.
				sock = undefined
				wantConnected = false
				wipeAuth()
				setStatus('unlinked', { qr: undefined, lastError: 'The QR code expired. Press Link to get a new one.' })
				return
			}
			const delay = code === DisconnectReason.restartRequired ? 0 : Math.min(60_000, 2000 * 2 ** attempts++)
			setStatus('connecting', { qr: undefined, lastError: why })
			log(`connection closed (${why}); reconnecting in ${delay} ms`)
			reconnectTimer = setTimeout(() => connect().catch(fail), delay)
		}
	})
}

function fail(error) {
	session.lastError = String(error?.message ?? error)
	log('error', { error: session.lastError })
	if (wantConnected) reconnectTimer = setTimeout(() => connect().catch(fail), Math.min(60_000, 2000 * 2 ** attempts++))
}

function attachCalls(socket) {
	manager?.destroy().catch(() => {})
	manager = createCallManager(socket)
	manager.on('error', error => log('call engine error', { error: String(error?.message ?? error) }))
	// No 'incoming' handler: calls to the number keep ringing on the phone, untouched.
}

function detachCalls(reason) {
	for (const rec of calls.values()) if (!rec.endedAt) finish(rec, { by: 'connection' }, reason)
	const old = manager
	manager = undefined
	old?.destroy().catch(() => {})
}

async function waitForStatus(statuses, ms) {
	const until = Date.now() + ms
	while (!statuses.includes(session.status) && Date.now() < until) await new Promise(r => setTimeout(r, 200))
	return statuses.includes(session.status)
}

function qrSvg(text) {
	const require = createRequire(import.meta.url)
	const QRCode = require('qrcode-terminal/vendor/QRCode')
	const level = require('qrcode-terminal/vendor/QRCode/QRErrorCorrectLevel')
	const code = new QRCode(-1, level.L)
	code.addData(text)
	code.make()
	const n = code.getModuleCount()
	let path = ''
	for (let r = 0; r < n; r++) for (let c = 0; c < n; c++) if (code.isDark(r, c)) path += `M${c + 4} ${r + 4}h1v1h-1z`
	return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ${n + 8} ${n + 8}" shape-rendering="crispEdges"><rect width="100%" height="100%" fill="#fff"/><path d="${path}"/></svg>`
}

function statusBody() {
	return {
		status: session.status,
		me: session.me,
		lastError: session.lastError,
		since: session.since,
		qrSvg: session.status === 'qr' && session.qr ? qrSvg(session.qr) : undefined,
		activeCalls: [...calls.values()].filter(r => !r.endedAt).length
	}
}

// ---- Text to speech ----------------------------------------------------------------------

function run(cmd, args, input, timeoutMs = 20_000) {
	return new Promise((resolve, reject) => {
		const child = spawn(cmd, args, { stdio: ['pipe', 'pipe', 'pipe'] })
		const out = []
		let err = ''
		const timer = setTimeout(() => child.kill('SIGKILL'), timeoutMs)
		child.stdout.on('data', d => out.push(d))
		child.stderr.on('data', d => (err += d).length > 4000 && (err = err.slice(-4000)))
		child.on('error', e => {
			clearTimeout(timer)
			reject(e)
		})
		child.on('close', code => {
			clearTimeout(timer)
			if (code === 0) resolve(Buffer.concat(out))
			else reject(new Error(`${cmd} exited with ${code}: ${err.trim().slice(0, 200)}`))
		})
		child.stdin.on('error', () => {})
		child.stdin.end(input)
	})
}

const silence = seconds => Buffer.alloc(Math.round(seconds * SAMPLE_RATE) * 2)

/** espeak-ng's robotic but local voice, as s16le mono 16 kHz. */
async function espeakPcm(text) {
	const wav = await run('espeak-ng', ['-v', TTS_VOICE, '-s', TTS_SPEED, '--stdin', '--stdout'], text)
	const pcm = await run(FFMPEG, ['-hide_banner', '-loglevel', 'error', '-i', 'pipe:0', '-f', 's16le', '-ac', '1', '-ar', String(SAMPLE_RATE), 'pipe:1'], wav)
	if (pcm.length < SAMPLE_RATE) throw new Error('espeak-ng produced no audio')
	return pcm
}

// ElevenLabs, when an API key is saved. A free account can use only ElevenLabs' default
// ("premade") voices over the API, so only those are offered. Each message read out is sent to
// ElevenLabs and uses its credits (1 a character with Multilingual v2, half with Flash).
const ELEVEN_API = (process.env.ELEVENLABS_API_URL || 'https://api.elevenlabs.io').replace(/\/+$/, '')
const TTS_FILE = join(STATE, 'tts.json')
const DEFAULT_VOICE = { id: 'hpp4J3VqNfWAUOO0d1Us', name: 'Bella - Professional, Bright, Warm' }
const MODELS = [
	{ id: 'eleven_multilingual_v2', name: 'Multilingual v2', note: 'the most natural, 1 credit a character' },
	{ id: 'eleven_flash_v2_5', name: 'Flash v2.5', note: 'quicker, half a credit a character' }
]
const SAMPLE_TEXT = 'Hello! This is how calls from your WhatsApp gateway will sound.'
const TRIES_PER_HOUR = 20
const SPEECH_CACHE = 10 // recent read-outs kept, so the same text again costs no credits

function loadTts() {
	try {
		return JSON.parse(readFileSync(TTS_FILE, 'utf8'))
	} catch {
		return {}
	}
}
let tts = loadTts()
function saveTts() {
	try {
		writeFileSync(`${TTS_FILE}.tmp`, JSON.stringify(tts), { mode: 0o600 })
		renameSync(`${TTS_FILE}.tmp`, TTS_FILE)
	} catch (error) {
		log(`couldn't save ${TTS_FILE}: ${error.message}`)
	}
}
const ttsVoiceId = () => tts.voiceId || DEFAULT_VOICE.id
const ttsModel = id => MODELS.find(m => m.id === (id ?? tts.modelId)) ?? MODELS[0]

class ElevenError extends Error {
	constructor(message, status) {
		super(message)
		this.status = status
	}
}

async function elevenError(res, key) {
	let code = ''
	let message = ''
	try {
		const body = await res.json()
		const d = body?.detail ?? body
		if (typeof d === 'string') message = d
		else if (d) {
			code = String(d.status ?? d.code ?? '')
			message = String(d.message ?? '')
		}
	} catch {
		/* not JSON */
	}
	const known = {
		detected_unusual_activity:
			'ElevenLabs turned off free use for this server ("unusual activity"; it does this to many free accounts used from cloud servers)',
		invalid_api_key: 'ElevenLabs refused the API key',
		missing_permissions: `The API key is missing a permission: ${message}`,
		quota_exceeded: "This month's ElevenLabs credits are used up",
		voice_not_found: 'ElevenLabs has no such voice',
		payment_required: 'That needs a paid ElevenLabs plan',
		paid_plan_required: 'That needs a paid ElevenLabs plan'
	}
	let text = known[code]
	if (!text && res.status === 401) text = `ElevenLabs refused the request${message ? `: ${message}` : ''}`
	if (!text && res.status === 402) text = 'That needs a paid ElevenLabs plan'
	text ??= `ElevenLabs answered ${res.status}${message ? `: ${message}` : ''}`
	if (key) text = text.replaceAll(key, '…')
	return new ElevenError(text.slice(0, 300), res.status)
}

async function eleven(path, { key = tts.apiKey, method = 'GET', body, timeoutMs = 15_000, keyOptional = false } = {}) {
	if (!key && !keyOptional) throw new ElevenError('No ElevenLabs API key is saved', 409)
	let res
	try {
		res = await fetch(ELEVEN_API + path, {
			method,
			headers: { ...(key ? { 'xi-api-key': key } : {}), ...(body ? { 'content-type': 'application/json' } : {}) },
			body: body ? JSON.stringify(body) : undefined,
			signal: AbortSignal.timeout(timeoutMs)
		})
	} catch (error) {
		throw new ElevenError(error?.name === 'TimeoutError' ? "ElevenLabs didn't answer in time" : `Couldn't reach ElevenLabs (${error?.cause?.code ?? error?.message ?? error})`, 502)
	}
	if (!res.ok) throw await elevenError(res, key)
	return res
}

let voicesCache
/** ElevenLabs' default voices, which a free account may use over the API (listed even without a key). */
async function freeVoices(key = tts.apiKey, fresh = false) {
	if (!fresh && voicesCache && voicesCache.key === (key || '') && Date.now() - voicesCache.at < 10 * 60_000) return voicesCache.voices
	const body = await (await eleven('/v1/voices', { key, keyOptional: true })).json()
	const voices = (body?.voices ?? [])
		.filter(v => v?.category === 'premade' && typeof v.voice_id === 'string' && /^[A-Za-z0-9]{1,64}$/.test(v.voice_id))
		.map(v => ({
			id: v.voice_id,
			name: String(v.name ?? v.voice_id),
			gender: v.labels?.gender,
			accent: v.labels?.accent,
			age: v.labels?.age,
			useCase: v.labels?.use_case ?? v.labels?.['use case'],
			description: v.description ?? v.labels?.description,
			previewUrl: typeof v.preview_url === 'string' ? v.preview_url : undefined
		}))
		.sort((a, b) => a.name.localeCompare(b.name))
	voicesCache = { key: key || '', at: Date.now(), voices }
	return voices
}

const pickVoice = (voices, wanted) =>
	voices.find(v => v.id === wanted) ?? voices.find(v => v.id === DEFAULT_VOICE.id) ?? voices.find(v => /^bella\b/i.test(v.name)) ?? voices[0]

let usageCache
async function elevenUsage() {
	if (tts.apiKey && usageCache?.key === tts.apiKey && Date.now() - usageCache.at < 60_000) return usageCache.value
	const s = await (await eleven('/v1/user/subscription', { timeoutMs: 8000 })).json()
	const value = {
		used: s.character_count,
		limit: s.character_limit,
		resetsAt: s.next_character_count_reset_unix ? s.next_character_count_reset_unix * 1000 : undefined,
		tier: s.tier
	}
	usageCache = { key: tts.apiKey, at: Date.now(), value }
	return value
}

/** The text in an ElevenLabs voice, as s16le mono 16 kHz. */
async function elevenPcm(text, voiceId = ttsVoiceId(), modelId = ttsModel().id) {
	const res = await eleven(`/v1/text-to-speech/${encodeURIComponent(voiceId)}?output_format=pcm_${SAMPLE_RATE}`, {
		method: 'POST',
		body: { text, model_id: modelId },
		timeoutMs: 30_000
	})
	let pcm = Buffer.from(await res.arrayBuffer())
	if (pcm.length % 2) pcm = pcm.subarray(0, pcm.length - 1)
	if (pcm.length < SAMPLE_RATE / 2) throw new ElevenError('ElevenLabs sent no audio', 502)
	return pcm
}

const speechCache = new Map()

/**
 * The text read out twice, as s16le mono 16 kHz: in the ElevenLabs voice when a key is saved,
 * else (or if ElevenLabs fails) by espeak-ng. note says why espeak-ng read it, if it did.
 */
async function speak(text) {
	let pcm
	let note
	if (tts.apiKey) {
		const cacheKey = `${ttsVoiceId()}|${ttsModel().id}|${text}`
		pcm = speechCache.get(cacheKey)
		if (!pcm) {
			try {
				pcm = await elevenPcm(text)
				speechCache.set(cacheKey, pcm)
				while (speechCache.size > SPEECH_CACHE) speechCache.delete(speechCache.keys().next().value)
				tts.lastUsedAt = Date.now()
				usageCache = undefined
			} catch (error) {
				note = `read by espeak-ng, as ElevenLabs failed: ${error.message}`
				Object.assign(tts, { lastError: error.message, lastErrorAt: Date.now() })
				log('ElevenLabs failed; espeak-ng reads it instead', { error: error.message })
			}
			saveTts()
		}
	}
	if (!tts.apiKey) note = 'read by espeak-ng, as no ElevenLabs key is saved'
	pcm ??= await espeakPcm(text)
	return { speech: Buffer.concat([silence(1), pcm, silence(1.2), pcm, silence(0.8)]), note }
}

function wavFile(pcm) {
	const h = Buffer.alloc(44)
	h.write('RIFF', 0)
	h.writeUInt32LE(36 + pcm.length, 4)
	h.write('WAVEfmt ', 8)
	h.writeUInt32LE(16, 16)
	h.writeUInt16LE(1, 20) // PCM
	h.writeUInt16LE(1, 22) // mono
	h.writeUInt32LE(SAMPLE_RATE, 24)
	h.writeUInt32LE(SAMPLE_RATE * 2, 28)
	h.writeUInt16LE(2, 32)
	h.writeUInt16LE(16, 34)
	h.write('data', 36)
	h.writeUInt32LE(pcm.length, 40)
	return Buffer.concat([h, pcm])
}

async function ttsStatus() {
	const body = {
		engine: tts.apiKey ? 'elevenlabs' : 'espeak-ng',
		keySet: Boolean(tts.apiKey),
		keyHint: tts.apiKey ? `…${tts.apiKey.slice(-4)}` : undefined,
		keySavedAt: tts.keySavedAt,
		voiceId: ttsVoiceId(),
		voiceName: tts.voiceName || DEFAULT_VOICE.name,
		modelId: ttsModel().id,
		models: MODELS,
		sampleText: SAMPLE_TEXT,
		lastError: tts.lastError,
		lastErrorAt: tts.lastErrorAt,
		lastUsedAt: tts.lastUsedAt
	}
	if (tts.apiKey) body.usage = await elevenUsage().catch(error => ({ error: error.message }))
	return body
}

const tries = []

// ---- Calls -------------------------------------------------------------------------------

const calls = new Map()

/** An endless audio source fed by the browser's microphone; silence when nothing arrived. */
class LiveAudio extends AudioResource {
	constructor(rec) {
		super(new Readable({ read() {} }), { metadata: undefined })
		this.rec = rec
	}
	get ended() {
		return this.rec.endedAt !== undefined
	}
	get readable() {
		return true
	}
	read() {
		const frame = new Int16Array(FRAME_SAMPLES)
		const queued = this.rec.mic.shift()
		if (queued) frame.set(queued)
		this.playbackDuration += (FRAME_SAMPLES * 1000) / SAMPLE_RATE
		return frame
	}
}

function pushMic(rec, data) {
	const bytes = Buffer.isBuffer(data) ? data : Buffer.from(data)
	const samples = new Int16Array(bytes.length >> 1)
	for (let i = 0; i < samples.length; i++) samples[i] = bytes.readInt16LE(i * 2)
	const joined = new Int16Array(rec.micPending.length + samples.length)
	joined.set(rec.micPending)
	joined.set(samples, rec.micPending.length)
	let i = 0
	for (; i + FRAME_SAMPLES <= joined.length; i += FRAME_SAMPLES) rec.mic.push(joined.slice(i, i + FRAME_SAMPLES))
	rec.micPending = joined.slice(i)
	while (rec.mic.length > MIC_QUEUE_FRAMES) rec.mic.shift()
}

function summary(rec) {
	return {
		id: rec.id,
		to: rec.to,
		mode: rec.mode,
		status: rec.status,
		rang: rec.rang,
		createdAt: rec.createdAt,
		answeredAt: rec.answeredAt,
		endedAt: rec.endedAt,
		talkMs: rec.answeredAt ? (rec.endedAt ?? Date.now()) - rec.answeredAt : 0,
		outcome: rec.outcome,
		reason: rec.reason
	}
}

function sendState(rec) {
	const ws = rec.audioSocket
	if (ws && ws.readyState === ws.OPEN) ws.send(JSON.stringify({ type: 'state', ...summary(rec) }))
}

function track(call, rec) {
	calls.set(rec.id, rec)
	call.on('stateChange', (_from, to) => {
		rec.status = to.status
		if (to.status === CallStatus.Ringing) {
			rec.rang = true
			startSpeech(rec) // ready by the time they answer; a phone that never rings costs no credits
		}
		if (to.status === CallStatus.Active && !rec.answeredAt) {
			rec.answeredAt = Date.now()
			rec.rang = true
			onAnswered(rec)
		}
		if (to.status === CallStatus.Ended) finish(rec, to.endReason)
		else sendState(rec)
	})
	call.on('error', error => log('call error', { id: rec.id, error: String(error?.message ?? error) }))
	rec.timers.push(
		setTimeout(() => {
			if (!rec.answeredAt && !rec.endedAt) {
				rec.noAnswer = true
				hangup(rec)
			}
		}, rec.ringSeconds * 1000),
		setTimeout(() => hangup(rec), (rec.mode === 'live' ? LIVE_MAX_SECONDS : rec.mode === 'say' ? SAY_MAX_SECONDS : rec.ringSeconds + 30) * 1000)
	)
	if (rec.mode === 'live') {
		rec.player = createAudioPlayer({ behaviors: { noSubscriber: 'play' } })
		rec.player.play(new LiveAudio(rec))
		rec.subscriptions.push(call.subscribe(rec.player))
		receive(rec)
		rec.timers.push(
			setTimeout(() => {
				if (!rec.audioSocket && !rec.endedAt) {
					rec.noAudio = true
					hangup(rec)
				}
			}, LIVE_ATTACH_SECONDS * 1000)
		)
	}
}

/** Forwards the other side's audio to the browser; subscribes again if the call's peer jid changes. */
function receive(rec) {
	let peer
	let stream
	const subscribe = () => {
		if (rec.endedAt || rec.call.peer === peer) return
		peer = rec.call.peer
		stream?.destroy()
		stream = rec.call.receiver.subscribe(peer)
		stream.on('error', () => {})
		stream.on('data', chunk => {
			const ws = rec.audioSocket
			if (ws && ws.readyState === ws.OPEN && ws.bufferedAmount < 256 * 1024) ws.send(chunk, { binary: true })
		})
	}
	const timer = setInterval(subscribe, 1000)
	rec.call.once('active', subscribe)
	subscribe()
	rec.cleanup.push(() => {
		clearInterval(timer)
		stream?.destroy()
	})
}

function onAnswered(rec) {
	if (rec.mode === 'ring') {
		// Nothing to say: they picked up, so the ring did its job.
		rec.timers.push(setTimeout(() => hangup(rec), 1500))
		return
	}
	if (rec.mode === 'say') {
		startSpeech(rec)
		rec.speechJob.then(
			({ speech, note }) => {
				if (rec.endedAt) return
				rec.ttsNote = note
				const player = createAudioPlayer()
				rec.player = player
				rec.subscriptions.push(rec.call.subscribe(player))
				player.on('stateChange', (from, to) => {
					if (to.status === AudioPlayerStatus.Idle && from.status !== AudioPlayerStatus.Idle) rec.timers.push(setTimeout(() => hangup(rec), 500))
				})
				player.on('error', error => {
					log('playback error', { id: rec.id, error: String(error?.message ?? error) })
					hangup(rec)
				})
				player.play(createAudioResource(Readable.from([speech]), { inputType: StreamType.Raw }))
			},
			error => {
				if (rec.endedAt) return
				rec.ttsFailed = `text to speech failed: ${error.message}`
				hangup(rec)
			}
		)
	}
}

function startSpeech(rec) {
	if (rec.mode !== 'say' || rec.speechJob || rec.endedAt) return
	rec.speechJob = speak(rec.text)
	rec.speechJob.catch(() => {}) // handled once they answer
}

function hangup(rec) {
	if (rec.endedAt || rec.hangingUp) return
	rec.hangingUp = true
	rec.call.hangup().catch(error => {
		log('hangup failed', { id: rec.id, error: String(error?.message ?? error) })
		finish(rec, { by: 'local' })
	})
	// If the engine never reports the end, close our side anyway.
	rec.timers.push(setTimeout(() => finish(rec, { by: 'local' }), 10_000))
}

function finish(rec, endReason, why) {
	if (rec.endedAt) return
	rec.endedAt = Date.now()
	rec.status = CallStatus.Ended
	rec.endReason = endReason
	const peerReason = endReason?.by === 'peer' ? String(endReason.reason ?? '') : ''
	if (rec.answeredAt && rec.ttsFailed) {
		rec.outcome = 'failed'
		rec.reason = `answered, but ${rec.ttsFailed}`
	} else if (rec.answeredAt) {
		rec.outcome = 'answered'
		rec.reason = endReason?.by === 'peer' ? 'they hung up' : endReason?.by === 'local' ? 'hung up from here' : describe(endReason)
		if (rec.ttsNote) rec.reason += `; ${rec.ttsNote}`
	} else if (rec.noAudio) {
		rec.outcome = 'failed'
		rec.reason = 'no browser audio connected'
	} else if (rec.noAnswer || /timeout/i.test(peerReason)) {
		rec.outcome = 'no_answer'
		rec.reason = rec.rang ? `no answer in ${rec.ringSeconds} s` : `it never rang (their phone may be offline), gave up after ${rec.ringSeconds} s`
	} else if (endReason?.by === 'peer') {
		rec.outcome = 'declined'
		rec.reason = peerReason ? `declined (${peerReason})` : 'declined'
	} else if (endReason?.by === 'local') {
		rec.outcome = 'cancelled'
		rec.reason = 'hung up before they answered'
	} else {
		rec.outcome = 'failed'
		rec.reason = why || describe(endReason)
	}
	for (const t of rec.timers) clearTimeout(t)
	for (const fn of rec.cleanup) fn()
	for (const s of rec.subscriptions) s.unsubscribe()
	rec.player?.stop()
	rec.text = undefined
	rec.mic.length = 0
	const ws = rec.audioSocket
	if (ws) {
		sendState(rec)
		ws.close(1000, 'call ended')
	}
	for (const resolve of rec.waiters.splice(0)) resolve()
	log(`call ${rec.id} to …${rec.to.split('@')[0].slice(-4)} ended: ${rec.outcome} (${rec.reason})`)
	setTimeout(() => calls.delete(rec.id), KEEP_ENDED_MS).unref()
}

function describe(endReason) {
	if (!endReason) return 'ended'
	if (endReason.by === 'media') return `media failed: ${endReason.reason}${endReason.detail ? ` (${endReason.detail})` : ''}`
	if (endReason.by === 'connection') return 'the linked device lost its connection'
	if (endReason.by === 'peer') return 'they hung up'
	return 'hung up from here'
}

async function placeCall(body) {
	const to = String(body.to ?? '')
	if (!/^[1-9][0-9]{6,14}@s\.whatsapp\.net$/.test(to)) return [400, { error: 'to must be a phone number chat ID (…@s.whatsapp.net)', code: 'bad_recipient' }]
	const mode = String(body.mode ?? '')
	if (!['live', 'say', 'ring'].includes(mode)) return [400, { error: 'mode must be live, say or ring', code: 'bad_request' }]
	const text = String(body.text ?? '').trim()
	if (mode === 'say' && !text) return [400, { error: 'say needs a text', code: 'bad_request' }]
	if ([...text].length > MAX_TEXT) return [400, { error: `The text is longer than ${MAX_TEXT} characters`, code: 'text_too_long' }]
	const ringSeconds = Math.max(10, Math.min(90, Math.round(Number(body.ringSeconds) || 45)))
	if (session.status !== 'open' || !manager) return [503, { error: "The calls device isn't linked and connected", code: 'calls_unavailable' }]
	if ([...calls.values()].filter(r => !r.endedAt).length >= MAX_ACTIVE)
		return [429, { error: `Already ${MAX_ACTIVE} calls in progress`, code: 'too_many_calls' }]

	if (userOf(sock?.user?.id) === to) return [400, { error: "That's this WhatsApp number itself", code: 'bad_recipient' }]
	try {
		// Baileys lists only the numbers that are on WhatsApp (and nothing when the query fails).
		const found = await sock.onWhatsApp(to.split('@')[0])
		if (Array.isArray(found) && found.length === 0) return [400, { error: `${to.split('@')[0]} isn't on WhatsApp`, code: 'not_on_whatsapp' }]
	} catch (error) {
		log('checking the number failed; calling anyway', { error: String(error?.message ?? error) })
	}

	let call
	try {
		call = await manager.place(to)
	} catch (error) {
		return [502, { error: `Placing the call failed: ${error?.message ?? error}`, code: 'call_failed' }]
	}
	const rec = {
		id: call.id,
		call,
		to,
		mode,
		ringSeconds,
		text: mode === 'say' ? text : undefined,
		status: call.status,
		rang: false,
		createdAt: Date.now(),
		timers: [],
		cleanup: [],
		subscriptions: [],
		waiters: [],
		mic: [],
		micPending: new Int16Array(0)
	}
	track(call, rec)
	log(`call ${rec.id} (${mode}) to …${to.split('@')[0].slice(-4)}`)
	return [201, summary(rec)]
}

// ---- HTTP and WebSocket server ----------------------------------------------------------

function send(res, status, body) {
	const data = JSON.stringify(body)
	res.writeHead(status, { 'content-type': 'application/json', 'cache-control': 'no-store' })
	res.end(data)
}

function readJSON(req, limit = 16 * 1024) {
	return new Promise((resolve, reject) => {
		let size = 0
		const chunks = []
		req.on('data', c => {
			size += c.length
			if (size > limit) {
				reject(new Error('body too large'))
				req.destroy()
			} else chunks.push(c)
		})
		req.on('end', () => {
			if (!size) return resolve({})
			try {
				resolve(JSON.parse(Buffer.concat(chunks).toString('utf8')))
			} catch {
				reject(new Error('invalid JSON'))
			}
		})
		req.on('error', reject)
	})
}

const callPath = /^\/calls\/([A-Za-z0-9._:-]{1,128})(\/wait|\/hangup|\/audio)?$/
const previewPath = /^\/tts\/voices\/([A-Za-z0-9]{1,64})\/preview$/

function sendAudio(res, type, data, cache = 'no-store') {
	res.writeHead(200, { 'content-type': type, 'content-length': data.length, 'cache-control': cache })
	res.end(data)
}

/** The /tts routes; false when the path isn't one of them. ElevenLabs' refusals answer 400. */
async function ttsRoute(req, res, method, path) {
	try {
		if (method === 'GET' && path === '/tts') return send(res, 200, await ttsStatus())
		if (method === 'PUT' && path === '/tts/key') {
			const key = String((await readJSON(req)).key ?? '').trim()
			if (!/^[A-Za-z0-9_-]{20,200}$/.test(key)) return send(res, 400, { error: "That doesn't look like an ElevenLabs API key", code: 'bad_request' })
			const voices = await freeVoices(key, true) // checks the key
			if (!voices.length) return send(res, 400, { error: 'ElevenLabs lists no free voices for this key', code: 'no_voices' })
			const voice = pickVoice(voices, tts.voiceId)
			tts = { ...tts, apiKey: key, keySavedAt: Date.now(), voiceId: voice.id, voiceName: voice.name, lastError: undefined, lastErrorAt: undefined }
			usageCache = undefined
			speechCache.clear()
			saveTts()
			log(`ElevenLabs key saved; voice ${voice.name}`)
			return send(res, 200, await ttsStatus())
		}
		if (method === 'DELETE' && path === '/tts/key') {
			tts = { voiceId: tts.voiceId, voiceName: tts.voiceName, modelId: tts.modelId }
			voicesCache = usageCache = undefined
			speechCache.clear()
			saveTts()
			log('ElevenLabs key removed; espeak-ng reads messages')
			return send(res, 200, await ttsStatus())
		}
		if (method === 'GET' && path === '/tts/voices') {
			const voices = await freeVoices()
			return send(res, 200, { voices: voices.map(({ previewUrl, ...v }) => ({ ...v, hasPreview: Boolean(previewUrl) })), voiceId: ttsVoiceId() })
		}
		if (method === 'PUT' && path === '/tts') {
			const body = await readJSON(req)
			const model = MODELS.find(m => m.id === body.modelId)
			if (!model) return send(res, 400, { error: 'Pick one of the models offered', code: 'bad_request' })
			const voice = (await freeVoices()).find(v => v.id === body.voiceId)
			if (!voice) return send(res, 400, { error: 'Pick one of the free voices', code: 'bad_request' })
			Object.assign(tts, { voiceId: voice.id, voiceName: voice.name, modelId: model.id })
			saveTts()
			log(`call voice: ${voice.name}, ${model.name}`)
			return send(res, 200, await ttsStatus())
		}
		const preview = method === 'GET' && previewPath.exec(path)
		if (preview) {
			const voice = (await freeVoices()).find(v => v.id === preview[1])
			const url = voice?.previewUrl
			if (!url || !(url.startsWith('https://') || url.startsWith(`${ELEVEN_API}/`))) return send(res, 404, { error: 'No sample for that voice', code: 'not_found' })
			const r = await fetch(url, { signal: AbortSignal.timeout(15_000) })
			const data = r.ok ? Buffer.from(await r.arrayBuffer()) : undefined
			if (!data || data.length > 4 << 20) return send(res, 502, { error: "Couldn't get ElevenLabs' sample", code: 'elevenlabs_failed' })
			const type = r.headers.get('content-type') ?? ''
			return sendAudio(res, /^audio\/[a-z0-9.+-]+$/i.test(type) ? type : 'audio/mpeg', data, 'private, max-age=3600')
		}
		if (method === 'POST' && path === '/tts/try') {
			const body = await readJSON(req)
			const text = String(body.text ?? '').trim() || SAMPLE_TEXT
			if ([...text].length > 200) return send(res, 400, { error: 'Try it with up to 200 characters', code: 'text_too_long' })
			const model = MODELS.find(m => m.id === body.modelId) ?? ttsModel()
			const voice = (await freeVoices()).find(v => v.id === (body.voiceId || ttsVoiceId()))
			if (!voice) return send(res, 400, { error: 'Pick one of the free voices', code: 'bad_request' })
			while (tries.length && tries[0] < Date.now() - 3600_000) tries.shift()
			if (tries.length >= TRIES_PER_HOUR) return send(res, 429, { error: `At most ${TRIES_PER_HOUR} tries an hour, to save credits`, code: 'rate_limited' })
			tries.push(Date.now())
			const pcm = await elevenPcm(text, voice.id, model.id)
			usageCache = undefined
			return sendAudio(res, 'audio/wav', wavFile(pcm))
		}
	} catch (error) {
		if (!(error instanceof ElevenError)) throw error
		send(res, error.status >= 400 && error.status < 500 ? 400 : 502, { error: error.message, code: 'elevenlabs_failed' })
		return true
	}
	return false
}

async function route(req, res) {
	const path = new URL(req.url ?? '/', 'http://calls').pathname
	const method = req.method
	if (method === 'GET' && path === '/status') return send(res, 200, statusBody())
	if (path.startsWith('/tts') && (await ttsRoute(req, res, method, path)) !== false) return
	if (method === 'POST' && path === '/link') {
		if (session.status === 'open') return send(res, 200, statusBody())
		wantConnected = true
		if (!sock) await connect()
		await waitForStatus(['qr', 'open'], 10_000)
		return send(res, 200, statusBody())
	}
	if (method === 'POST' && path === '/link/code') {
		const body = await readJSON(req)
		const phone = String(body.phone ?? '').replace(/\D/g, '')
		if (phone.length < 7 || phone.length > 15) return send(res, 400, { error: 'Give the phone number with its country code', code: 'bad_request' })
		if (session.status === 'open') return send(res, 409, { error: 'Already linked', code: 'already_linked' })
		wantConnected = true
		if (!sock) await connect()
		if (!(await waitForStatus(['qr'], 15_000))) return send(res, 503, { error: "WhatsApp didn't get ready for linking; try again", code: 'not_ready' })
		const code = await sock.requestPairingCode(phone)
		return send(res, 200, { code: code.length === 8 ? `${code.slice(0, 4)}-${code.slice(4)}` : code })
	}
	if (method === 'POST' && path === '/unlink') {
		wantConnected = false
		clearTimeout(reconnectTimer)
		detachCalls('the calls device was unlinked')
		const old = sock
		sock = undefined
		if (old) {
			try {
				await old.logout('unlinked from the WhatsApp gateway')
			} catch {
				old.end(undefined)
			}
		}
		wipeAuth()
		setStatus('unlinked', { qr: undefined, me: undefined, lastError: undefined })
		log('unlinked')
		return send(res, 200, statusBody())
	}
	if (method === 'POST' && path === '/calls') {
		const [status, body] = await placeCall(await readJSON(req))
		return send(res, status, body)
	}
	const m = callPath.exec(path)
	if (m) {
		const rec = calls.get(m[1])
		if (!rec) return send(res, 404, { error: 'No such call', code: 'not_found' })
		if (method === 'GET' && !m[2]) return send(res, 200, summary(rec))
		if (method === 'GET' && m[2] === '/wait') {
			if (!rec.endedAt) {
				await new Promise(resolve => {
					const timer = setTimeout(resolve, 15 * 60 * 1000)
					rec.waiters.push(() => {
						clearTimeout(timer)
						resolve()
					})
					req.on('close', resolve)
				})
			}
			return send(res, 200, summary(rec))
		}
		if (method === 'POST' && m[2] === '/hangup') {
			hangup(rec)
			return send(res, 200, summary(rec))
		}
	}
	send(res, 404, { error: 'Not found', code: 'not_found' })
}

const server = createServer((req, res) => {
	route(req, res).catch(error => {
		log('request failed', { path: req.url, error: String(error?.message ?? error) })
		if (!res.headersSent) send(res, error?.message === 'invalid JSON' || error?.message === 'body too large' ? 400 : 500, { error: String(error?.message ?? error) })
	})
})

const wss = new WebSocketServer({ noServer: true, maxPayload: 64 * 1024 })

server.on('upgrade', (req, socket, head) => {
	const m = callPath.exec(new URL(req.url ?? '/', 'http://calls').pathname)
	const rec = m && m[2] === '/audio' ? calls.get(m[1]) : undefined
	if (!rec || rec.mode !== 'live' || rec.endedAt || rec.audioSocket) {
		socket.end('HTTP/1.1 409 Conflict\r\nConnection: close\r\n\r\n')
		return
	}
	wss.handleUpgrade(req, socket, head, ws => {
		rec.audioSocket = ws
		sendState(rec)
		ws.on('message', (data, isBinary) => {
			if (isBinary) return pushMic(rec, data)
			let msg
			try {
				msg = JSON.parse(String(data))
			} catch {
				return
			}
			if (msg?.type === 'hangup') hangup(rec)
		})
		ws.on('close', () => {
			if (rec.audioSocket === ws) rec.audioSocket = undefined
			hangup(rec) // the browser left: end the call
		})
		ws.on('error', () => {})
	})
})

function socketGroupId(name) {
	for (const line of readFileSync('/etc/group', 'utf8').split('\n')) {
		const [group, , gid] = line.split(':')
		if (group === name) return Number(gid)
	}
	return undefined
}

if (existsSync(SOCKET)) unlinkSync(SOCKET)
server.listen(SOCKET, () => {
	chmodSync(SOCKET, 0o660)
	const gid = socketGroupId(SOCKET_GROUP)
	if (gid !== undefined && gid !== process.getgid()) {
		try {
			chownSync(SOCKET, process.getuid(), gid)
		} catch (error) {
			log(`couldn't give the socket to group ${SOCKET_GROUP}: ${error.message}`)
		}
	}
	log(`whatsapp-calls listening on ${SOCKET}`)
	if (registered()) {
		wantConnected = true
		connect().catch(fail)
	}
})

let stopping = false
async function stop() {
	if (stopping) return
	stopping = true
	wantConnected = false
	for (const rec of calls.values()) if (!rec.endedAt) hangup(rec)
	await new Promise(r => setTimeout(r, 1500))
	sock?.end(undefined)
	server.close()
	process.exit(0)
}
process.on('SIGTERM', stop)
process.on('SIGINT', stop)
