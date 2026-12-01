import { describe, expect, it } from 'vitest';

import {
  dateTimeField,
  isObject,
  objectBody,
  stringArray,
  stringField,
  uuidField,
} from '../src/lib/wire-primitives';

describe('wire identities', () => {
  it('rejects the nil UUID even though its spelling is valid', () => {
    expect(() => uuidField('00000000-0000-0000-0000-000000000000', 'customer_id')).toThrow(
      'customer_id must be a non-nil UUID',
    );
  });
});

// The picker decoders (HoldPicker, SeatMapPicker) share these validators. Each
// throwing case asserts the exact TypeError message: toThrow(new TypeError(msg))
// compares the full message, so a longer or different message fails.
describe('wire objects', () => {
  it.each([
    ['a number', 7],
    ['null', null],
    ['an array', []],
  ])('isObject rejects %s', (_label, value) => {
    expect(isObject(value)).toBe(false);
  });

  it('objectBody rejects an array with the field name', () => {
    expect(() => objectBody([], 'reservation')).toThrow(new TypeError('reservation must be an object'));
  });

  it('objectBody returns the same object reference', () => {
    const body = { hold_id: 'h' };
    expect(objectBody(body, 'reservation')).toBe(body);
  });
});

describe('wire strings', () => {
  it('stringField rejects a non-string', () => {
    expect(() => stringField(7, 'fee_code')).toThrow(new TypeError('fee_code must be a non-empty string'));
  });

  it('stringField rejects an empty string', () => {
    expect(() => stringField('', 'fee_code')).toThrow(new TypeError('fee_code must be a non-empty string'));
  });

  it('stringField returns the string verbatim when no maximum is given', () => {
    expect(stringField(' A ', 'label')).toBe(' A ');
  });

  it('stringField applies a maximum of zero without a length suffix', () => {
    expect(() => stringField('A', 'label', 0)).toThrow(new TypeError('label must be a non-empty string'));
  });

  it('stringField counts code points, not UTF-16 code units', () => {
    const value = '🎟'.repeat(200);
    expect(stringField(value, 'seat_identity', 200)).toBe(value);
  });

  it('stringField accepts a string at the maximum', () => {
    const value = 'A'.repeat(200);
    expect(stringField(value, 'seat_identity', 200)).toBe(value);
  });

  it('stringField rejects a string one past the maximum', () => {
    expect(() => stringField('A'.repeat(201), 'seat_identity', 200)).toThrow(
      new TypeError('seat_identity must be a non-empty string of at most 200 characters'),
    );
  });
});

describe('wire string arrays', () => {
  it('stringArray rejects a non-array with the field name', () => {
    expect(() => stringArray({}, 'seats', 200)).toThrow(new TypeError('seats must be an array'));
  });

  it('stringArray applies the maximum to each item with its index', () => {
    expect(() => stringArray(['A', 'BCD'], 'seats', 2)).toThrow(
      new TypeError('seats[1] must be a non-empty string of at most 2 characters'),
    );
  });

  it('stringArray rejects exact duplicates', () => {
    expect(() => stringArray(['A', 'A'], 'seats', 200)).toThrow(
      new TypeError('seats must not contain duplicates'),
    );
  });

  it('stringArray keeps distinct case variants in input order', () => {
    expect(stringArray(['b', 'B', 'a'], 'seats', 200)).toEqual(['b', 'B', 'a']);
  });
});

describe('RFC 3339 wire dates', () => {
  it.each([
    '2024-02-29T23:59:59Z',
    '2024-02-29t23:59:59z',
    '2026-09-04T12:30:45.123456+05:30',
    '2000-02-29T00:00:00-00:45',
  ])('accepts %s', (value) => {
    expect(dateTimeField(value, 'timestamp')).toBe(value);
  });

  it.each([
    '2025-02-29T00:00:00Z',
    '1900-02-29T00:00:00Z',
    '2026-04-31T00:00:00Z',
    '2026-00-01T00:00:00Z',
    '2026-01-01T24:00:00Z',
    '2026-01-01T00:60:00Z',
    '2026-01-01T00:00:60Z',
    '2016-12-31T23:59:60Z',
    '2026-01-01T00:00:00+24:00',
  ])('rejects %s', (value) => {
    expect(() => dateTimeField(value, 'timestamp')).toThrow('timestamp must be an RFC 3339 date-time');
  });
});
