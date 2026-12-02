package controller

type Subscription struct {
	SubId  string
	UserId string
	F      func(eventType string, payload any)
}

// Trigger calls the subscriptions of userid one after another, in the order Trigger is called.
// The lock is released first, so a subscription may unsubscribe itself.
func (this *Controller) Trigger(userid string, eventType string, payload any) {
	this.subMux.Lock()
	matching := []func(eventType string, payload any){}
	for _, sub := range this.subscriptions {
		if sub.UserId == userid {
			matching = append(matching, sub.F)
		}
	}
	this.subMux.Unlock()
	for _, f := range matching {
		f(eventType, payload)
	}
}

func (this *Controller) Unsubscribe(subId string) {
	this.subMux.Lock()
	defer this.subMux.Unlock()
	newList := []Subscription{}
	for _, sub := range this.subscriptions {
		if sub.SubId != subId {
			newList = append(newList, sub)
		}
	}
	this.subscriptions = newList
}

// Subscribe registers f for the events of userId. Trigger calls f synchronously from the request
// that caused the event, so f must return promptly.
func (this *Controller) Subscribe(subId string, userId string, f func(eventType string, payload any)) {
	this.subMux.Lock()
	defer this.subMux.Unlock()
	this.subscriptions = append(this.subscriptions, Subscription{
		SubId:  subId,
		UserId: userId,
		F:      f,
	})
}
