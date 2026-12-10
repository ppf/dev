"use strict";

const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const readline = require("node:readline");

const rawAddon = (process.env.DEV_PARAKEET_ADDON || "").trim();
const rawModelDir = (process.env.DEV_PARAKEET_MODEL_DIR || "").trim();
const addonPath = rawAddon ? path.resolve(rawAddon) : "";
const modelDir = rawModelDir ? path.resolve(rawModelDir) : "";

function providerFor(addon) {
	const dir = path.dirname(addon);
	if (!fs.existsSync(path.join(dir, "no-arena.cfg"))) return "cpu";
	try {
		process.chdir(dir);
		return "cpu:no-arena.cfg";
	} catch {
		return "cpu";
	}
}

async function initRecognizer() {
	if (!addonPath || !modelDir) throw new Error("missing addon or model path");
	const mod = { exports: {} };
	process.dlopen(mod, addonPath);
	const addon = mod.exports;
	if (!addon || typeof addon.createOfflineRecognizerAsync !== "function") {
		throw new Error("invalid sherpa-onnx addon");
	}
	const cpus = typeof os.availableParallelism === "function" ? os.availableParallelism() : os.cpus().length;
	const numThreads = Math.min(4, Math.max(1, cpus || 1));
	const file = (name) => path.join(modelDir, name);
	const recognizer = await addon.createOfflineRecognizerAsync({
		featConfig: { sampleRate: 16000, featureDim: 80 },
		modelConfig: {
			transducer: {
				encoder: file("encoder.int8.onnx"),
				decoder: file("decoder.int8.onnx"),
				joiner: file("joiner.int8.onnx"),
			},
			tokens: file("tokens.txt"),
			numThreads,
			provider: providerFor(addonPath),
			debug: 0,
			modelType: "nemo_transducer",
		},
	});
	return { addon, recognizer };
}

function readWavSamples(wavPath) {
	const buf = fs.readFileSync(wavPath);
	if (buf.length < 12 || buf.toString("ascii", 0, 4) !== "RIFF" || buf.toString("ascii", 8, 12) !== "WAVE") {
		throw new Error("invalid wav header");
	}
	let fmt = 0, channels = 0, sampleRate = 0, bits = 0;
	let dataOff = -1, dataLen = 0;
	for (let off = 12; off + 8 <= buf.length; ) {
		const id = buf.toString("ascii", off, off + 4);
		const size = buf.readUInt32LE(off + 4);
		const start = off + 8;
		const end = Math.min(buf.length, start + size);
		if (id === "fmt " && end - start >= 16) {
			fmt = buf.readUInt16LE(start);
			channels = buf.readUInt16LE(start + 2);
			sampleRate = buf.readUInt32LE(start + 4);
			bits = buf.readUInt16LE(start + 14);
		} else if (id === "data") {
			dataOff = start;
			dataLen = end - start;
		}
		if (fmt !== 0 && dataOff >= 0) break;
		off = start + size + (size & 1);
	}
	if (fmt !== 1 || channels !== 1 || bits !== 16 || sampleRate <= 0 || dataOff < 0) {
		throw new Error("unsupported wav format");
	}
	const count = dataLen >> 1;
	const samples = new Float32Array(count);
	for (let i = 0; i < count; i++) {
		samples[i] = buf.readInt16LE(dataOff + (i << 1)) / 32768;
	}
	return { samples, sampleRate };
}

function splitSamples(samples, sampleRate) {
	const maxSamples = 90 * sampleRate;
	const searchSamples = 20 * sampleRate;
	const win = Math.max(1, Math.floor(sampleRate / 50));
	const parts = [];
	let start = 0;
	while (samples.length - start > maxSamples) {
		const limit = start + maxSamples;
		let end = limit;
		let quietest = Infinity;
		for (let w = limit - win; w >= limit - searchSamples && w >= start; w -= win) {
			let energy = 0;
			for (let i = w; i < w + win; i++) energy += samples[i] * samples[i];
			if (energy < quietest) {
				quietest = energy;
				end = w + (win >> 1);
			}
		}
		parts.push(samples.subarray(start, end));
		start = end;
	}
	parts.push(samples.subarray(start));
	return parts;
}

async function decodeWav(loaded, wavPath) {
	const { samples, sampleRate } = readWavSamples(wavPath);
	if (samples.length === 0) return "";
	const out = [];
	for (const part of splitSamples(samples, sampleRate)) {
		const stream = loaded.addon.createOfflineStream(loaded.recognizer);
		loaded.addon.acceptWaveformOffline(stream, { samples: part, sampleRate });
		await loaded.addon.decodeOfflineStreamAsync(loaded.recognizer, stream);
		const parsed = JSON.parse(loaded.addon.getOfflineStreamResultAsJson(stream));
		const text = typeof parsed?.text === "string" ? parsed.text.trim() : "";
		if (text) out.push(text);
	}
	return out.join(" ");
}

let initFailed = false;
const ready = initRecognizer().catch((err) => {
	initFailed = true;
	throw err;
});
ready.catch(() => {});

let chain = Promise.resolve();
const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("line", (line) => {
	if (!line.trim()) return;
	chain = chain.then(async () => {
		let id = 0;
		try {
			const req = JSON.parse(line);
			id = typeof req.id === "number" ? req.id : 0;
			if (typeof req.wav !== "string" || !req.wav) throw new Error("missing wav path");
			const loaded = await ready;
			const text = await decodeWav(loaded, req.wav);
			process.stdout.write(JSON.stringify({ id, text }) + "\n");
		} catch (err) {
			const msg = err && err.message ? String(err.message) : "transcription failed";
			process.stdout.write(JSON.stringify({ id, error: msg }) + "\n");
			if (initFailed) {
				process.exitCode = 1;
				rl.close();
			}
		}
	});
});
rl.on("close", () => {
	chain.finally(() => process.exit(process.exitCode || 0));
});
