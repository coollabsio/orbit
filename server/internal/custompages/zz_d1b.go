package custompages

import "context"

// AdminView is the custom page policy as Admin → Settings shows it: ORBIT_FRAME_ORIGINS (its origins only in
// the listed mode), or else the saved policy with all its origins (the custom_pages field of the admin settings).
func (s *Store) AdminView(ctx context.Context) (PolicyView, error) {
	if s.environment != nil {
		return view(*s.environment), nil
	}
	return s.saved(ctx)
}
