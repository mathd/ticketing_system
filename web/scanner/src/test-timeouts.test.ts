import { getConfig } from '@testing-library/react'
import { expect, it } from 'vitest'
import { BOUND_MS } from './test/page-fixture'

// TKT-606: pin the live scanner test budgets so a silent config or setup revert
// fails immediately rather than reintroducing load-dependent timeouts.
it('sets Testing Library asyncUtilTimeout from test-setup', () => {
  expect(getConfig().asyncUtilTimeout).toBe(5_000)
})

it('sets the Vitest default testTimeout from vite.config', ({ task }) => {
  expect(task.timeout).toBe(45_000)
})

it('sets the shared fixture BOUND_MS wait limit', () => {
  expect(BOUND_MS).toBe(10_000)
})
