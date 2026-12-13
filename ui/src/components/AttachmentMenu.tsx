import { useRef, useState } from 'react';
import { usePresence } from '../transitions';

// The composer's “+” button: a menu offering the photo gallery (an image-only
// picker, which mobile browsers open as the gallery) or any files. Shared by the
// session prompt and quick send so both offer the same choices.
export function AttachmentMenu({ onFiles, disabled, className }: { onFiles: (files: File[]) => void; disabled?: boolean; className?: string }) {
  const fileRef = useRef<HTMLInputElement>(null);
  const photoRef = useRef<HTMLInputElement>(null);
  const [open, setOpen] = useState(false);
  const { mounted, closing } = usePresence(open);
  const pick = (input: HTMLInputElement | null) => {
    setOpen(false);
    input?.click();
  };
  const onChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    onFiles(Array.from(e.target.files ?? []));
    e.target.value = '';
  };
  return (
    <div className={`attachment-menu-wrap${className ? ` ${className}` : ''}`}>
      <input ref={fileRef} className="visually-hidden" type="file" multiple aria-label="Attach files" onChange={onChange} />
      <input ref={photoRef} className="visually-hidden" type="file" accept="image/*" multiple aria-label="Attach photos" onChange={onChange} />
      <button
        type="button"
        className="btn attach-btn"
        disabled={disabled}
        onClick={() => setOpen((was) => !was)}
        title="Add an attachment"
        aria-label="Add an attachment"
        aria-expanded={open}
        aria-haspopup="menu"
      >
        <svg viewBox="0 0 16 16" aria-hidden="true">
          <path d="M8 3v10M3 8h10" />
        </svg>
      </button>
      {mounted && (
        <div className={`attachment-menu${closing ? ' closing' : ''}`} role="menu">
          <button type="button" role="menuitem" onClick={() => pick(photoRef.current)}>
            Photo gallery
          </button>
          <button type="button" role="menuitem" onClick={() => pick(fileRef.current)}>
            Files
          </button>
        </div>
      )}
    </div>
  );
}
