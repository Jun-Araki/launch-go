<?php

const LOG_FILENAME = '/\Alaravel(?:-[0-9]{4}-[0-9]{2}-[0-9]{2})?\.log\z/';
const ENTRY_START = '/^(?:\[\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?\] [^\s:]+\.(?:DEBUG|INFO|NOTICE|WARNING|ERROR|CRITICAL|ALERT|EMERGENCY):|\{"message":)/mi';
const MAX_ENTRIES = 50;
const PAGE_BYTES = 768 * 1024;
const MAX_ENTRY_BYTES = 2 * 1024 * 1024;
const BLOCK_BYTES = 64 * 1024;

function regularLogStat($path)
{
    $stat = @lstat($path);
    return $stat && ($stat['mode'] & 0170000) === 0100000 && $stat['nlink'] === 1 ? $stat : null;
}

function readRange($handle, $start, $length)
{
    if ($length === 0) {
        return '';
    }
    if (fseek($handle, $start) !== 0) {
        exit(49);
    }
    $data = stream_get_contents($handle, $length);
    if ($data === false || strlen($data) !== $length) {
        exit(49);
    }
    return $data;
}

function fingerprint($handle, $stat, $offset)
{
    $start = max(0, $offset - 512);
    return hash('sha256', $stat['dev'] . ':' . $stat['ino'] . ':' . readRange($handle, $start, $offset - $start));
}

// Scan backwards for entry boundaries, then read each entry forwards so that
// context and stack-trace lines keep their original order. The overlap lets a
// header be recognized when it spans two blocks.
function entryStarts($handle, $end)
{
    for ($right = $end; $right > 0; $right = $left) {
        $left = max(0, $right - BLOCK_BYTES);
        $start = max(0, $left - 1);
        $block = readRange($handle, $start, min($end, $right + 256) - $start);
        preg_match_all(ENTRY_START, $block, $matches, PREG_OFFSET_CAPTURE);
        foreach (array_reverse($matches[0]) as $match) {
            $offset = $start + $match[1];
            if ($offset >= $left && $offset < $right && $offset > 0) {
                yield $offset;
            }
        }
    }
    yield 0;
}

function readPage($handle, $stat, $cursor, $page)
{
    $end = $stat['size'];
    if ($cursor !== '') {
        list($offset, $hash) = explode(':', $cursor, 2);
        $end = (int) $offset;
        if ($end > $stat['size'] || !hash_equals(fingerprint($handle, $stat, $end), $hash)) {
            exit(49);
        }
    }
    if ($end === 0) {
        return $page;
    }

    $initialHash = fingerprint($handle, $stat, $end);
    $snapshotEnd = $end;
    $remaining = PAGE_BYTES;
    foreach (entryStarts($handle, $end) as $start) {
        $size = $end - $start;
        if ($page['entries'] && $size > $remaining) {
            $page['next_cursor'] = $end . ':' . fingerprint($handle, $stat, $end);
            break;
        }
        $length = min($size, MAX_ENTRY_BYTES);
        $page['entries'][] = [
            'offset' => $start,
            'raw' => base64_encode(readRange($handle, $start, $length)),
            'truncated' => $size > $length,
        ];
        $remaining -= $length;
        $end = $start;
        if ($end > 0 && ($remaining <= 0 || count($page['entries']) >= MAX_ENTRIES)) {
            $page['next_cursor'] = $end . ':' . fingerprint($handle, $stat, $end);
            break;
        }
    }

    if (!hash_equals($initialHash, fingerprint($handle, $stat, $snapshotEnd))) {
        exit(49);
    }
    return $page;
}

list(, $action, $directory, $file, $cursor, $revision) = $argv;
if (($file !== '' && !preg_match(LOG_FILENAME, $file)) || ($action === 'clear' && $file === '')) {
    exit(44);
}

$root = realpath(dirname(dirname(dirname($directory))));
$resolved = realpath($directory);
if ($resolved !== false && ($root === false || strpos($resolved, $root . DIRECTORY_SEPARATOR) !== 0)) {
    exit(44);
}

$page = ['files' => [], 'file' => '', 'entries' => []];
if ($action === 'read' && $resolved !== false) {
    $names = @scandir($resolved, SCANDIR_SORT_DESCENDING);
    if ($names === false) {
        exit(1);
    }
    $modified = [];
    foreach ($names as $name) {
        if (preg_match(LOG_FILENAME, $name) && ($stat = regularLogStat($resolved . '/' . $name))) {
            $modified[$name] = $stat['mtime'];
        }
    }
    arsort($modified, SORT_NUMERIC);
    $page['files'] = array_keys($modified);
    if ($file === '' && $page['files']) {
        $file = $page['files'][0];
    }
}

if ($file !== '') {
    $path = $resolved . '/' . $file;
    $before = $resolved !== false ? regularLogStat($path) : null;
    if (!$before) {
        exit($cursor === '' ? 44 : 49);
    }
    $handle = @fopen($path, $action === 'clear' ? 'r+b' : 'rb');
    if (!$handle || !flock($handle, $action === 'clear' ? LOCK_EX : LOCK_SH)) {
        exit(1);
    }
    $stat = fstat($handle);
    clearstatcache(true, $path);
    $current = regularLogStat($path);
    if (!$stat || !$current || $stat['dev'] !== $current['dev'] || $stat['ino'] !== $current['ino']) {
        exit(49);
    }

    if ($action === 'clear') {
        exit(ftruncate($handle, 0) && fflush($handle) ? 0 : 1);
    }
    $page['file'] = $file;
    if ($cursor === '') {
        $page['revision'] = hash('sha256', $file . ':' . $stat['size'] . ':' . fingerprint($handle, $stat, $stat['size']));
    }
    if ($revision !== '' && $page['revision'] === $revision) {
        $page['unchanged'] = true;
    } else {
        $page = readPage($handle, $stat, $cursor, $page);
    }
}

echo json_encode($page);
