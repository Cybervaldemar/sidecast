import { readFileSync } from 'node:fs';
import { buildWails } from './build-wails.mjs';

if (process.platform !== 'win32' || process.arch !== 'x64')
  throw new Error('The experimental HEVC build requires Windows x64.');

const version = JSON.parse(readFileSync('package.json', 'utf8')).version;
buildWails('build/windows-amd64/sidecast-windows-amd64-hevc-30mbit.exe', version, {}, 'hevc');
