'use strict';

// deviceName is the name suggested to pair this browser under. Pairing under a name drops the session that has it, and a
// session holds for one browser and address: a Mac's browsers each get their own, never the phone's.
function deviceName(ua, touchPoints, host) {
  if (/iPhone|iPod/.test(ua)) return 'iPhone';
  if (/iPad/.test(ua) || (/Macintosh/.test(ua) && touchPoints > 1)) return 'iPad'; // an iPad says it is a Mac
  if (/Android/.test(ua)) return 'Android';
  const [, browser] = [[/Electron\//, 'Desktop app'], [/Edg\//, 'Edge'], [/Firefox\//, 'Firefox'], [/Chrome\//, 'Chrome'], [/Safari\//, 'Safari']]
    .find(([re]) => re.test(ua)) || [null, 'Browser'];
  return browser + (/Macintosh/.test(ua) ? ' on Mac' : '') + ' (' + host + ')';
}
