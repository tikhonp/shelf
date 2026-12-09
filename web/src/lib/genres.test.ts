import { expect, test } from 'vitest'
import { checkGenre, checkGenreValue, partAtCaret, splitGenreParts, suggestGenres } from './genres'

const lib = [
  { name: 'Rock', albums: 40 },
  { name: 'Jazz', albums: 30 },
  { name: 'Jazz-Rock', albums: 14 },
  { name: 'Art Rock', albums: 12 },
  { name: 'Post-Punk', albums: 10 },
  { name: 'Synth-Pop', albums: 9 },
  { name: 'Electronic', albums: 20 },
  { name: 'Drum & Bass', albums: 8 },
  { name: 'R&B', albums: 7 },
  { name: 'Psychedelic Rock', albums: 6 },
  { name: 'Chanson Française', albums: 5 },
  { name: 'Punk', albums: 11 },
  { name: 'Pop', albums: 25 },
  { name: 'Джаз-рок', albums: 4 },
]

test('empty and exact matches', () => {
  expect(checkGenre('', lib)).toBeNull()
  expect(checkGenre('   ', lib)).toBeNull()
  expect(checkGenre('Jazz-Rock', lib)).toEqual({ status: 'exact', similar: [] })
  expect(checkGenre('  Jazz-Rock  ', lib)).toEqual({ status: 'exact', similar: [] })
})

test('capitalization differences report case status with canonical library casing', () => {
  expect(checkGenre('jazz-rock', lib)).toEqual({ status: 'case', similar: [{ name: 'Jazz-Rock', albums: 14 }] })
  expect(checkGenre('ROCK', lib)).toEqual({ status: 'case', similar: [{ name: 'Rock', albums: 40 }] })
})

test('punctuation, spacing, conjunction, diacritic, and Unicode separator mismatches flag possible typos', () => {
  expect(checkGenre('jazz rock', lib)).toEqual({ status: 'typo', similar: [{ name: 'Jazz-Rock', albums: 14 }] })
  expect(checkGenre('Post Punk', lib)).toEqual({ status: 'typo', similar: [{ name: 'Post-Punk', albums: 10 }] })
  expect(checkGenre('Synthpop', lib)).toEqual({ status: 'typo', similar: [{ name: 'Synth-Pop', albums: 9 }] })
  expect(checkGenre('Drum and Bass', lib)).toEqual({ status: 'typo', similar: [{ name: 'Drum & Bass', albums: 8 }] })
  expect(checkGenre("Drum 'n' Bass", lib)).toEqual({ status: 'typo', similar: [{ name: 'Drum & Bass', albums: 8 }] })
  expect(checkGenre('RnB', lib)).toEqual({ status: 'typo', similar: [{ name: 'R&B', albums: 7 }] })
  expect(checkGenre('Chanson Francaise', lib)).toEqual({ status: 'typo', similar: [{ name: 'Chanson Française', albums: 5 }] })
  expect(checkGenre('джаз рок', lib)).toEqual({ status: 'typo', similar: [{ name: 'Джаз-рок', albums: 4 }] })
})

test('spelling typos, transpositions, and swapped words are caught without short-word false positives', () => {
  expect(checkGenre('Rock Jazz', lib)?.similar[0]?.name).toBe('Jazz-Rock')
  expect(checkGenre('Jazz-Rok', lib)?.similar[0]?.name).toBe('Jazz-Rock')
  expect(checkGenre('Electroinc', lib)?.similar[0]?.name).toBe('Electronic')
  expect(checkGenre('Jaz', lib)?.similar[0]?.name).toBe('Jazz')
  expect(checkGenre('Jaz-Rok', lib)?.similar[0]?.name).toBe('Jazz-Rock')
  expect(checkGenre('Psycadelic Rock', lib)?.similar[0]?.name).toBe('Psychedelic Rock')

  // Distinct short genres must not false-flag as typos of another genre.
  expect(checkGenre('Funk', lib)).toEqual({ status: 'new', similar: [] })
  expect(checkGenre('Bop', lib)).toEqual({ status: 'new', similar: [] })
  expect(checkGenre('Rap', lib)).toEqual({ status: 'new', similar: [] })
  expect(checkGenre('Folk', lib)).toEqual({ status: 'new', similar: [] })
  expect(checkGenre('Krautrock', lib)).toEqual({ status: 'new', similar: [] })
})

test('suggestGenres ranks prefix, word, substring, and typo matches by relevance and popularity', () => {
  expect(suggestGenres('', lib, ['Rock']).slice(0, 3).map((g) => g.name)).toEqual(['Jazz', 'Pop', 'Electronic'])
  expect(suggestGenres('jazz', lib).map((g) => g.name)).toEqual(['Jazz', 'Jazz-Rock'])
  expect(suggestGenres('jazz rock', lib).map((g) => g.name)).toEqual(['Jazz-Rock'])
  expect(suggestGenres('rock', lib).map((g) => g.name)).toEqual(['Rock', 'Jazz-Rock', 'Art Rock', 'Psychedelic Rock'])
  expect(suggestGenres('electroinc', lib).map((g) => g.name)).toEqual(['Electronic'])
  expect(suggestGenres('Krautrock', lib)).toEqual([])
})

test('combined genre tags split by configured separators and check each part independently', () => {
  expect(splitGenreParts('Jazz; Rock')).toEqual([
    { text: 'Jazz', start: 0, end: 4 },
    { text: 'Rock', start: 6, end: 10 },
  ])
  expect(checkGenreValue('Jazz; Rock', lib)).toEqual({ multi: true, issues: [] })
  expect(checkGenreValue('Jazz / Rock, Pop', lib)).toEqual({ multi: true, issues: [] })

  const typo = checkGenreValue('Jazz; jazz rock', lib)
  expect(typo.multi).toBe(true)
  expect(typo.issues).toEqual([
    { part: { text: 'jazz rock', start: 6, end: 15 }, status: 'typo', similar: [{ name: 'Jazz-Rock', albums: 14 }] },
  ])

  expect(partAtCaret('Jazz; ro', 8)).toEqual({ part: { text: 'ro', start: 6, end: 8 }, others: ['Jazz'] })
  expect(partAtCaret('Jazz; ', 6)).toEqual({ part: { text: '', start: 6, end: 6 }, others: ['Jazz'] })
  expect(partAtCaret('Jazz; Rock', 2)).toEqual({ part: { text: 'Jazz', start: 0, end: 4 }, others: ['Rock'] })

  // Custom Navidrome separators and disabled splitting.
  expect(checkGenreValue('Jazz|Rock', lib, ['|'])).toEqual({ multi: true, issues: [] })
  expect(checkGenreValue('Jazz; Pop', lib, ['|']).issues[0]?.status).toBe('new')
  expect(checkGenreValue('Jazz; Pop', lib, []).issues[0]?.status).toBe('new')
})
