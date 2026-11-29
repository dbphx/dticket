import { describe, expect, it } from 'vitest';
import { ApiError } from '../src/api.js';
import {
  accountBody, accountProblems, detailsBody, dobProblem, emailProblem, normalizeUsername, passwordProblem, serverProblems,
  usernameProblem,
} from '../src/profile-rules.js';

const NOW = new Date('2026-11-29T05:00:00Z'); // 12:00 in Vietnam

describe('username rule (^[a-z][a-z0-9._]{2,29}$ after lower-casing)', () => {
  it('accepts 3–30 characters starting with a letter, case-insensitively', () => {
    expect(usernameProblem('an.nguyen_9')).toBeNull();
    expect(usernameProblem('  AnNguyen ')).toBeNull();
    expect(normalizeUsername('  AnNguyen ')).toBe('annguyen');
    expect(usernameProblem('abc')).toBeNull();
    expect(usernameProblem('a'.repeat(30))).toBeNull();
  });
  it('refuses too short / long, a leading digit or dot, other characters', () => {
    for (const bad of ['', 'ab', 'a'.repeat(31), '9abc', '.abc', 'an nguyen', 'an-nguyen', 'nguyễn', 'an@x']) {
      expect(usernameProblem(bad), bad).toBe('usernameRule');
    }
  });
});

describe('password rule (8–72, a letter and a digit, not the username / phone)', () => {
  it('accepts a good password', () => {
    expect(passwordProblem('matkhau123', 'annguyen', '+84912345678')).toBeNull();
    expect(passwordProblem('mật khẩu 1', '', null)).toBeNull(); // Vietnamese letters count as letters
  });
  it('names what is wrong', () => {
    expect(passwordProblem('', 'an', null)).toBe('passwordRequired');
    expect(passwordProblem('abc123', 'an', null)).toBe('passwordLength');
    expect(passwordProblem('a1'.repeat(37), 'an', null)).toBe('passwordLength');
    expect(passwordProblem('abcdefgh', 'an', null)).toBe('passwordWeak');
    expect(passwordProblem('12345678', 'an', null)).toBe('passwordWeak');
    expect(passwordProblem('abc\n12345', 'an', null)).toBe('passwordChars');
    expect(passwordProblem('Annguyen1', 'annguyen1', null)).toBe('passwordIdentity');
    expect(passwordProblem('0912345678', 'an', '+84912345678')).toBe('passwordWeak'); // digits only fail first
  });
  it('a phone number alone is never a password (digits only), a phone with a letter is', () => {
    expect(passwordProblem('84912345678', 'an', '+84912345678')).toBe('passwordWeak');
    expect(passwordProblem('a84912345678', 'an', '+84912345678')).toBeNull();
  });
});

describe('date of birth (optional, age 13–120 in Vietnam), e-mail (optional)', () => {
  it('dob', () => {
    expect(dobProblem('', NOW)).toBeNull();
    expect(dobProblem('2000-02-30', NOW)).toBe('dobInvalid');
    expect(dobProblem('29/11/2000', NOW)).toBe('dobInvalid');
    expect(dobProblem('2013-11-29', NOW)).toBeNull(); // 13 today
    expect(dobProblem('2013-11-30', NOW)).toBe('dobAge'); // 13 tomorrow
    expect(dobProblem('1906-11-29', NOW)).toBeNull(); // 120 today
    expect(dobProblem('1905-11-29', NOW)).toBe('dobAge'); // 121
  });
  it('email', () => {
    expect(emailProblem('')).toBeNull();
    expect(emailProblem('an@example.com')).toBeNull();
    expect(emailProblem('an@example')).toBe('emailInvalid');
  });
});

describe('the account form', () => {
  const ok = { username: 'AnNguyen', password: 'matkhau123', confirm: 'matkhau123', fullName: ' Nguyễn  Văn An ', email: '', dateOfBirth: '', gender: '' };
  it('a complete form has no problem; the body leaves out the empty optional fields', () => {
    expect(accountProblems(ok, '+84912345678', NOW)).toEqual({});
    expect(accountBody(ok)).toEqual({ username: 'annguyen', password: 'matkhau123', fullName: 'Nguyễn Văn An' });
    expect(accountBody({ ...ok, email: ' an@example.com ', dateOfBirth: '1990-05-01', gender: 'female' }))
      .toEqual({ username: 'annguyen', password: 'matkhau123', fullName: 'Nguyễn Văn An', email: 'an@example.com', dateOfBirth: '1990-05-01', gender: 'female' });
  });
  it('every field is checked at once', () => {
    expect(accountProblems({ username: '1a', password: 'short', confirm: '', fullName: 'A', email: 'x', dateOfBirth: '2020-01-01', gender: 'x' }, null, NOW))
      .toEqual({ username: 'usernameRule', password: 'passwordLength', fullName: 'nameInvalid', email: 'emailInvalid', dateOfBirth: 'dobAge', gender: 'genderInvalid' });
    expect(accountProblems({ ...ok, confirm: 'matkhau124' }, null, NOW)).toEqual({ confirm: 'confirmMismatch' });
  });
  it('PATCH /v1/me sends empty details as null (clears them)', () => {
    expect(detailsBody({ fullName: 'Nguyễn An', email: '', dateOfBirth: '', gender: '' }))
      .toEqual({ fullName: 'Nguyễn An', email: null, dateOfBirth: null, gender: null });
  });
});

describe('server issues → field problems', () => {
  it('maps the api field messages', () => {
    const e = new ApiError(400, 'VALIDATION_FAILED', { fields: {
      username: "username must be 3-30 characters: a letter, then letters, digits, '.' or '_'",
      password: 'password must contain at least one letter and one digit',
      dateOfBirth: 'age must be 13-120 years', email: 'invalid e-mail address', fullName: 'required',
    } });
    expect(serverProblems(e)).toEqual({ username: 'usernameRule', password: 'passwordWeak', dateOfBirth: 'dobAge', email: 'emailInvalid', fullName: 'nameInvalid' });
    expect(serverProblems(new ApiError(400, 'VALIDATION_FAILED', { fields: { newPassword: 'password must be 8-72 characters' } }))).toEqual({ newPassword: 'passwordLength' });
    expect(serverProblems(new ApiError(400, 'VALIDATION_FAILED', { fields: { newPassword: 'password must not be your username or phone number' } }))).toEqual({ newPassword: 'passwordIdentity' });
    expect(serverProblems(new ApiError(400, 'VALIDATION_FAILED', { fields: { currentPassword: 'wrong password' } }))).toEqual({ currentPassword: 'currentWrong' });
    expect(serverProblems(new ApiError(400, 'VALIDATION_FAILED', { fields: { currentPassword: 'required' } }))).toEqual({ currentPassword: 'currentRequired' });
  });
  it('maps every exact string the api sends (backend identity password.go / profile.go)', () => {
    const f = (field: string, msg: string) => serverProblems(new ApiError(400, 'VALIDATION_FAILED', { fields: { [field]: msg } }));
    const SERVER: [string, string, string][] = [
      ['username', "username must be 3-30 characters: a letter, then letters, digits, '.' or '_'", 'usernameRule'],
      ['username', 'This username is taken.', 'usernameTaken'],
      ['password', 'required', 'passwordRequired'],
      ['password', 'password must be 8-72 characters', 'passwordLength'],
      ['password', 'password contains invalid characters', 'passwordChars'],
      ['password', 'password must contain at least one letter and one digit', 'passwordWeak'],
      ['password', 'password must not be your username or phone number', 'passwordIdentity'],
      ['newPassword', 'required', 'passwordRequired'],
      ['newPassword', 'password must be 8-72 characters', 'passwordLength'],
      ['newPassword', 'password contains invalid characters', 'passwordChars'],
      ['newPassword', 'password must contain at least one letter and one digit', 'passwordWeak'],
      ['newPassword', 'password must not be your username or phone number', 'passwordIdentity'],
      ['currentPassword', 'required', 'currentRequired'],
      ['currentPassword', 'wrong password', 'currentWrong'],
      ['fullName', 'required', 'nameInvalid'],
      ['fullName', 'invalid characters', 'nameInvalid'],
      ['fullName', 'must be 2-100 characters', 'nameInvalid'],
      ['email', 'invalid e-mail address', 'emailInvalid'],
      ['dateOfBirth', 'must be a date YYYY-MM-DD', 'dobInvalid'],
      ['dateOfBirth', 'age must be 13-120 years', 'dobAge'],
      ['gender', 'must be male, female, other or undisclosed', 'genderInvalid'],
    ];
    for (const [field, msg, want] of SERVER) expect(f(field, msg), `${field}: ${msg}`).toEqual({ [field]: want });
  });
  it('USERNAME_TAKEN is the username field; other refusals are not about fields', () => {
    expect(serverProblems(new ApiError(409, 'USERNAME_TAKEN'))).toEqual({ username: 'usernameTaken' });
    expect(serverProblems(new ApiError(409, 'ACCOUNT_ALREADY_SET'))).toBeNull();
    expect(serverProblems(new ApiError(429, 'RATE_LIMITED'))).toBeNull();
    expect(serverProblems(new Error('x'))).toBeNull();
  });
});
