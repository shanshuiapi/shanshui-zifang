import { useId, useLayoutEffect, useRef, useState, type KeyboardEvent } from 'react'
import { Icon } from '../icons'
import type { QuickContact } from './QuickSettings'
import './quick.css'

export function matchesContact(contact: QuickContact, query: string) {
  const needle = query.trim().toLowerCase()
  return contact.Name.toLowerCase().includes(needle) || contact.Address.toLowerCase().includes(needle)
}

type Props = {
  contacts: QuickContact[]
  current: string
  onBack: () => void
  onChoose: (address: string) => void
}

export function ContactPicker({ contacts, current, onBack, onChoose }: Props) {
  const listId = useId()
  const highlighted = useRef<HTMLButtonElement>(null)
  const [query, setQuery] = useState('')
  const [index, setIndex] = useState(() => Math.max(0, contacts.findIndex(row => row.Address === current)))
  const results = contacts.filter(row => matchesContact(row, query))
  const active = Math.min(index, results.length - 1)
  useLayoutEffect(() => {
    highlighted.current?.scrollIntoView({ block: 'nearest' })
  }, [active, query])

  function navigate(event: KeyboardEvent<HTMLInputElement>) {
    if (event.nativeEvent.isComposing || event.keyCode === 229 || active < 0) return
    switch (event.key) {
      case 'ArrowDown':
        setIndex(Math.min(active + 1, results.length - 1))
        break
      case 'ArrowUp':
        setIndex(Math.max(0, active - 1))
        break
      case 'Home':
      case 'End':
        if (query) return
        setIndex(event.key === 'Home' ? 0 : results.length - 1)
        break
      case 'Enter':
        if (event.repeat || event.shiftKey || event.ctrlKey || event.altKey || event.metaKey) return
        onChoose(results[active].Address)
        break
      default:
        return
    }
    event.preventDefault()
  }

  return (
    <>
      <div className="wallet-form quick-picker">
        <input
          autoFocus
          type="search"
          role="combobox"
          aria-label="搜索收款人"
          placeholder="搜索备注或收款地址"
          aria-autocomplete="list"
          aria-expanded="true"
          aria-controls={listId}
          aria-activedescendant={active >= 0 ? `${listId}-${active}` : undefined}
          autoComplete="off"
          spellCheck={false}
          value={query}
          onChange={event => {
            setQuery(event.target.value)
            setIndex(0)
          }}
          onKeyDown={navigate}
        />
        <div id={listId} role="listbox" aria-label="常用收款人" className="wallet-scroll quick-scroll quick-picker-list">
          {results.map(({ Address, Name }, i) => (
            <button
              key={Address}
              id={`${listId}-${i}`}
              ref={i === active ? highlighted : undefined}
              type="button"
              role="option"
              value={Address}
              tabIndex={-1}
              data-highlighted={i === active}
              aria-selected={Address === current}
              onClick={() => onChoose(Address)}
            >
              <strong>{Name}</strong>
              <span>{Address}</span>
              {Address === current && <Icon name="check" size={16} />}
            </button>
          ))}
          {!results.length && <p className="wallet-notice">没有匹配的收款人。</p>}
        </div>
      </div>
      <footer className="wizard-footer payment-footer">
        <span className="wallet-notice" role="status">{results.length} 位收款人</span>
        <button type="button" className="btn btn-secondary" onClick={onBack}>返回转账</button>
      </footer>
    </>
  )
}
