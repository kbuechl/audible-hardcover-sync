import { render, screen } from '@testing-library/react'
import { describe, it, expect } from 'vitest'
import ReviewRow from './ReviewRow'
import type { ReviewItem } from '../types'

const base: ReviewItem = {
  asin: 'A1', title: 'Dune', author: 'Frank Herbert', shared: false, status: 'Listening',
  percentComplete: 40, decision: '', canRemove: false,
}

describe('ReviewRow', () => {
  it('shows the Kids profile badge only on books shared with a kids profile', () => {
    const { rerender } = render(
      <ul><ReviewRow item={{ ...base, kidsShared: true }} selected={false} onToggle={() => {}}>{null}</ReviewRow></ul>,
    )
    expect(screen.getByText('Kids profile')).toBeInTheDocument()
    rerender(<ul><ReviewRow item={base} selected={false} onToggle={() => {}}>{null}</ReviewRow></ul>)
    expect(screen.queryByText('Kids profile')).not.toBeInTheDocument()
  })
})
